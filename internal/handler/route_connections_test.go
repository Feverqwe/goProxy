package handler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goProxy/internal/cache"
	"goProxy/internal/config"
	"goProxy/internal/logging"

	"github.com/txthinking/socks5"
	"golang.org/x/net/dns/dnsmessage"
)

func newRouteTestHandler(t *testing.T, cfg *config.ProxyConfig) (*ProxyHandler, *cache.CacheManager) {
	t.Helper()
	logger := logging.NewLogger(environmentTestLoggerConfig{})
	t.Cleanup(func() { _ = logger.Close() })
	cacheManager := cache.NewCacheManager()
	return NewProxyHandler(cfg, cacheManager, logger), cacheManager
}

func TestHTTPKeepAliveFollowsChangedUpstream(t *testing.T) {
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.RemoteAddr)
	}))
	closed := make(chan string, 4)
	origin.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- conn.RemoteAddr().String()
		}
	}
	origin.Start()
	defer origin.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "want CONNECT", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := rw.Flush(); err != nil {
			t.Error(err)
			return
		}
		request, err := http.ReadRequest(rw.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		request.Body.Close()
		conn.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 8\r\n\r\nupstream"))
	}))
	defer upstream.Close()

	cfg := &config.ProxyConfig{
		DefaultProxy: "direct",
		Proxies:      map[string]string{"direct": "", "upstream": upstream.URL, "block": "#"},
	}
	handler, cacheManager := newRouteTestHandler(t, cfg)
	// Keep the transport's real IPv6 pool key while dialing a loopback test
	// server on an unprivileged port.
	handler.proxyServer.Tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "[::1]:80" {
			addr = origin.Listener.Addr().String()
		}
		return handler.dialContext(ctx, network, addr)
	}
	defer handler.proxyServer.Tr.CloseIdleConnections()
	server := httptest.NewServer(handler)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	get := func(addr string, wantStatus int) string {
		t.Helper()
		response, err := client.Get(addr)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != wantStatus {
			t.Fatalf("GET = %d, %q, %v", response.StatusCode, body, err)
		}
		return string(body)
	}
	const host = "::1"
	const withoutPort = "http://[::1]/"
	const withPort = "http://[::1]:80/"
	first := get(withoutPort, http.StatusOK)
	unchanged := get(origin.URL, http.StatusOK)

	// A changed lookup between reloads still allows reuse of a direct socket.
	handler.decision.hostCache.Add(host, ProxyDecisionResult{Proxy: "upstream"})
	if got := get(withPort, http.StatusOK); got != first {
		t.Fatalf("route lookup closed the existing keep-alive: %q, want %q", got, first)
	}

	// Blocking a request happens before keep-alive reuse.
	handler.decision.hostCache.Add(host, ProxyDecisionResult{Proxy: "block"})
	get(withPort, http.StatusForbidden)
	handler.decision.hostCache.Add(host, ProxyDecisionResult{Proxy: "upstream"})

	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := fmt.Sprintf(`defaultProxy: direct
proxies:
  direct: ""
  upstream: %q
logLevel: none
rules:
  - proxy: upstream
    hosts: %q
`, upstream.URL, host)
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	updated, err := config.LoadConfig(path, cacheManager, nil, true, handler.logger, false)
	if err != nil {
		t.Fatal(err)
	}
	handler.UpdateConfig(updated, cacheManager)
	select {
	case addr := <-closed:
		if addr != first {
			t.Fatalf("reload closed %q, want %q", addr, first)
		}
	case <-time.After(time.Second):
		t.Fatal("reload did not close the old direct socket")
	}
	if got := get(withPort, http.StatusOK); got != "upstream" {
		t.Fatalf("request reused the previous route: %q", got)
	}
	if got := get(origin.URL, http.StatusOK); got != unchanged {
		t.Fatalf("unchanged route lost its keep-alive connection: %q, want %q", got, unchanged)
	}
}

func TestConnectTunnelClosesOnlyOnChangedRoute(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "still connected")
	}))
	defer target.Close()

	handler, cacheManager := newRouteTestHandler(t, &config.ProxyConfig{
		DefaultProxy: "direct", Proxies: map[string]string{"direct": ""},
	})
	proxyServer := httptest.NewServer(handler)
	defer proxyServer.Close()

	conn, err := net.DialTimeout("tcp", proxyServer.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	targetAddress := target.Listener.Addr().String()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddress, targetAddress); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v, %v", response, err)
	}

	handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "renamed", Proxies: map[string]string{"renamed": ""}}, cacheManager)
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddress); err != nil {
		t.Fatal(err)
	}
	response, err = http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("unchanged tunnel: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "still connected" {
		t.Fatalf("unchanged tunnel: %q, %v", body, err)
	}

	handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "block", Proxies: map[string]string{"block": "#"}}, cacheManager)
	assertRouteReadClosed(t, reader)
}

func assertRouteReadClosed(t *testing.T, reader io.Reader) {
	t.Helper()
	_, err := reader.Read(make([]byte, 1))
	var timeout net.Error
	if err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("expected a closed connection, got %v", err)
	}
}

func TestRegistrationAfterReloadUsesCurrentRoute(t *testing.T) {
	base := &config.ProxyConfig{DefaultProxy: "direct", Proxies: map[string]string{"direct": ""}}
	handler, cacheManager := newRouteTestHandler(t, base)
	oldDecision := handler.decision
	for _, test := range []struct {
		name      string
		proxyURL  string
		sourceIP  string
		wantClose bool
	}{
		{name: "unchanged"},
		{name: "changed proxy", proxyURL: "http://127.0.0.1:8080", wantClose: true},
		{name: "changed source", sourceIP: "127.0.0.2", wantClose: true},
		{name: "blocked", proxyURL: "#", wantClose: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, peer := net.Pipe()
			defer peer.Close()
			handler.UpdateConfig(&config.ProxyConfig{
				DefaultProxy: "egress", Proxies: map[string]string{"egress": test.proxyURL}, ExternalIp4: test.sourceIP,
			}, cacheManager)
			tracked, err := handler.registerConnection(context.Background(), conn, oldDecision, routedDestination{host: "127.0.0.1"}, routeFor(oldDecision, ""), nil)
			if tracked != nil {
				defer tracked.Close()
			}
			if test.wantClose && !errors.Is(err, errRouteChanged) || !test.wantClose && err != nil {
				t.Fatalf("late registration = %v, want closed: %v", err, test.wantClose)
			}
			if test.wantClose {
				peer.SetReadDeadline(time.Now().Add(time.Second))
				assertRouteReadClosed(t, peer)
			}
		})
	}
}

func TestTCPDialChecksRouteBeforeContactingUpstream(t *testing.T) {
	var connectRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connectRequests.Add(1)
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	handler, cacheManager := newRouteTestHandler(t, &config.ProxyConfig{
		DefaultProxy: "original", Proxies: map[string]string{"original": upstream.URL},
	})
	selected := requestRoute{handler.decision, "127.0.0.1", upstream.URL}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), requestRouteContextKey, selected), time.Second)
	defer cancel()

	handler.UpdateConfig(&config.ProxyConfig{
		DefaultProxy: "renamed", Proxies: map[string]string{"renamed": upstream.URL},
	}, cacheManager)
	conn, err := handler.dialContext(ctx, "tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatalf("dial with an unchanged upstream after reload: %v", err)
	}
	conn.Close()
	if got := connectRequests.Load(); got != 1 {
		t.Fatalf("unchanged upstream received %d CONNECT requests, want 1", got)
	}

	handler.UpdateConfig(&config.ProxyConfig{
		DefaultProxy: "block", Proxies: map[string]string{"block": "#"},
	}, cacheManager)
	conn, err = handler.dialContext(ctx, "tcp", "127.0.0.1:80")
	if conn != nil {
		conn.Close()
		t.Error("blocked dial returned a connection")
	}
	if !errors.Is(err, errRouteChanged) {
		t.Errorf("blocked dial error = %v, want %v", err, errRouteChanged)
	}
	if got := connectRequests.Load(); got != 1 {
		t.Errorf("old upstream received another CONNECT after blocking reload")
	}
}

func TestObsoleteUDPRouteDoesNotStartDial(t *testing.T) {
	oldProxyURL := "socks5://127.0.0.1:1080"
	handler, cacheManager := newRouteTestHandler(t, &config.ProxyConfig{
		DefaultProxy: "proxy", Proxies: map[string]string{"proxy": oldProxyURL},
	})
	oldDecision := handler.decision
	oldRoute, _ := udpRouteFor(oldDecision, oldProxyURL)
	handler.UpdateConfig(&config.ProxyConfig{
		DefaultProxy: "direct", Proxies: map[string]string{"direct": ""},
	}, cacheManager)

	destination := routedDestination{host: "127.0.0.1", udp: true}
	_, err := handler.openRoutedConnection(context.Background(), oldDecision, destination, oldRoute, nil, func() (net.Conn, error) {
		t.Error("obsolete UDP route started dialing")
		return nil, errors.New("unexpected UDP dial")
	})
	if !errors.Is(err, errRouteChanged) {
		t.Fatalf("obsolete UDP route error = %v, want %v", err, errRouteChanged)
	}
}

func TestSOCKS5TCPAndUDPCloseOnRouteChange(t *testing.T) {
	targetTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetTCP.Close()

	targetUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer targetUDP.Close()
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	cfg := &config.ProxyConfig{DefaultProxy: "direct", Proxies: map[string]string{"direct": ""}}
	handler, cacheManager := newRouteTestHandler(t, cfg)
	socks := NewSocksHandler(handler)
	defer socks.Close()
	server := &socks5.Server{UDPConn: relay}

	clientTCP, proxyTCP := tcpConnectionPair(t)
	defer clientTCP.Close()
	defer proxyTCP.Close()
	clientTCP.SetDeadline(time.Now().Add(2 * time.Second))
	tcpPort := targetTCP.Addr().(*net.TCPAddr).Port
	loopback := []byte{127, 0, 0, 1}
	request := socks5.NewRequest(socks5.CmdConnect, socks5.ATYPIPv4, loopback, []byte{byte(tcpPort >> 8), byte(tcpPort)})
	tcpDone := make(chan error, 1)
	go func() { tcpDone <- socks.TCPHandle(server, proxyTCP.(*net.TCPConn), request) }()
	reply, err := socks5.NewReplyFrom(clientTCP)
	if err != nil || reply.Rep != socks5.RepSuccess {
		t.Fatalf("SOCKS5 connect: %v, %v", reply, err)
	}

	udpPort := targetUDP.LocalAddr().(*net.UDPAddr).Port
	datagram := socks5.NewDatagram(socks5.ATYPIPv4, loopback, []byte{byte(udpPort >> 8), byte(udpPort)}, []byte("hello"))
	clientUDP := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 43210}
	if err := socks.UDPHandle(server, clientUDP, datagram); err != nil {
		t.Fatal(err)
	}
	targetUDP.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 32)
	_, firstAddr, err := targetUDP.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	key := clientUDP.String() + "->" + datagram.Address() + "\x00\x00\x00\x00"
	session, ok := socks.udpManager.Get(key)
	if !ok {
		t.Fatal("direct UDP was not tracked")
	}

	handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "renamed", Proxies: map[string]string{"renamed": ""}}, cacheManager)
	if err := socks.UDPHandle(server, clientUDP, datagram); err != nil {
		t.Fatal(err)
	}
	_, nextAddr, err := targetUDP.ReadFromUDP(buf)
	if err != nil || nextAddr.String() != firstAddr.String() {
		t.Fatalf("unchanged UDP was disconnected: %v, %v", nextAddr, err)
	}

	handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "block", Proxies: map[string]string{"block": "#"}}, cacheManager)
	assertRouteReadClosed(t, clientTCP)
	select {
	case <-tcpDone:
	case <-time.After(time.Second):
		t.Fatal("SOCKS5 TCP forwarding did not stop")
	}
	if _, ok := session.conn(); ok {
		t.Fatal("blocked UDP session still open")
	}
}

func TestReloadStopsActiveHTTPResponse(t *testing.T) {
	streamDone := make(chan struct{})
	stopServer := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(streamDone)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "a")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-stopServer:
		}
	}))
	defer origin.Close()
	defer close(stopServer)
	handler, cacheManager := newRouteTestHandler(t, &config.ProxyConfig{
		DefaultProxy: "direct", Proxies: map[string]string{"direct": ""},
	})
	proxyServer := httptest.NewServer(handler)
	defer proxyServer.Close()
	proxyURL, err := url.Parse(proxyServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var buf [1]byte
	if _, err := io.ReadFull(response.Body, buf[:]); err != nil || buf[0] != 'a' {
		t.Fatalf("HTTP response didn't start: %q, %v", buf, err)
	}

	handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "block", Proxies: map[string]string{"block": "#"}}, cacheManager)
	select {
	case <-streamDone:
	case <-ctx.Done():
		t.Fatal("active HTTP connection stayed open")
	}
	if _, err := response.Body.Read(buf[:]); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active HTTP response was not stopped, read error %v", err)
	}
}

type delayedCloseConn struct {
	net.Conn
	closing chan struct{}
	release chan struct{}
}

func (c *delayedCloseConn) Close() error {
	close(c.closing)
	<-c.release
	return c.Conn.Close()
}

func TestReloadCoordinatesWithConcurrentRegistration(t *testing.T) {
	handler, cacheManager := newRouteTestHandler(t, &config.ProxyConfig{
		DefaultProxy: "direct", Proxies: map[string]string{"direct": ""},
	})
	oldDecision := handler.decision
	destination := routedDestination{host: "127.0.0.1"}
	oldRoute := routeFor(oldDecision, "")
	conn, peer := net.Pipe()
	defer peer.Close()
	delayed := &delayedCloseConn{Conn: conn, closing: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(delayed.release) })
	defer release()
	if _, err := handler.registerConnection(context.Background(), delayed, oldDecision, destination, oldRoute, nil); err != nil {
		t.Fatal(err)
	}
	completed := make(chan struct{})
	go func() {
		defer close(completed)
		handler.UpdateConfig(&config.ProxyConfig{DefaultProxy: "block", Proxies: map[string]string{"block": "#"}}, cacheManager)
	}()
	select {
	case <-delayed.closing:
	case <-time.After(time.Second):
		t.Fatal("reload did not start closing the previous route")
	}

	inFlight, inFlightPeer := net.Pipe()
	defer inFlightPeer.Close()
	registration := make(chan error, 1)
	go func() {
		tracked, err := handler.registerConnection(context.Background(), inFlight, oldDecision, destination, oldRoute, nil)
		if tracked != nil {
			tracked.Close()
		}
		registration <- err
	}()

	cancelled, cancelledPeer := net.Pipe()
	defer cancelledPeer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := handler.registerConnection(ctx, cancelled, oldDecision, destination, oldRoute, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled dial was registered: %v", err)
	}

	release()
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("reload did not finish")
	}
	select {
	case err := <-registration:
		if !errors.Is(err, errRouteChanged) {
			t.Fatalf("obsolete dial registered during reload: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("obsolete dial still awaiting registration")
	}
}

func TestReloadChecksOpenRoutesWithoutDNSQueries(t *testing.T) {
	dnsAddr := startTestDNSServer(t, []dnsmessage.AResource{{A: [4]byte{203, 0, 113, 1}}})
	var lookups atomic.Int32
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		lookups.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, dnsAddr)
	}}
	defer func() { net.DefaultResolver = previous }()

	base := &config.ProxyConfig{DefaultProxy: "direct", Proxies: map[string]string{"direct": ""}}
	handler, cacheManager := newRouteTestHandler(t, base)
	if _, err := cacheManager.ResolveHost("cached.example.test"); err != nil {
		t.Fatal(err)
	}
	loadRules := func(rules string) *config.ProxyConfig {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		yaml := "defaultProxy: direct\nproxies:\n  direct: ''\n  block: '#'\nlogLevel: none\nrules:\n" + rules
		if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadConfig(path, cacheManager, nil, true, handler.logger, false)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	register := func(host string) *routedConn {
		t.Helper()
		conn, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		decision := handler.decision
		tracked, err := handler.registerConnection(context.Background(), conn, decision, routedDestination{host: host}, routeFor(decision, ""), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tracked.Close() })
		return tracked.(*routedConn)
	}
	hostMatch := register("allow.example.test")
	cached := register("cached.example.test")
	uncached := register("uncached.example.test")
	blockedIP := register("192.0.2.4")
	before := lookups.Load()
	handler.UpdateConfig(loadRules(`  - proxy: direct
    hosts: allow.example.test
    ips: 203.0.113.0/24
  - proxy: block
    ips: 192.0.2.0/24
`), cacheManager)

	for _, tt := range []struct {
		name       string
		conn       *routedConn
		wantClosed bool
	}{
		{name: "known host match", conn: hostMatch},
		{name: "cached DNS", conn: cached},
		{name: "uncached DNS", conn: uncached, wantClosed: true},
		{name: "blocked literal IP", conn: blockedIP, wantClosed: true},
	} {
		if got := tt.conn.closed.Load(); got != tt.wantClosed {
			t.Errorf("%s: closed = %v, want %v", tt.name, got, tt.wantClosed)
		}
	}
	excluded := register("127.0.0.1")
	updated := loadRules(`  - proxy: block
    ips: unresolved-rule.example.test !127.0.0.1
`)
	handler.UpdateConfig(updated, cacheManager)
	handler.UpdateConfig(updated, cacheManager)
	if excluded.closed.Load() {
		t.Error("connection closed despite the matching IP exclusion")
	}
	if !cached.closed.Load() {
		t.Error("connection stayed open when the unknown IP rule can match")
	}
	handler.UpdateConfig(loadRules(`  - proxy: block
    ips: '!unresolved-rule.example.test'
`), cacheManager)
	if excluded.closed.Load() {
		t.Error("an unresolved exclusion cannot make an otherwise unmatched rule match")
	}
	handler.UpdateConfig(loadRules(`  - proxy: block
    ips: 127.0.0.1 !unresolved-rule.example.test
`), cacheManager)
	if !excluded.closed.Load() {
		t.Error("connection stayed open when an unresolved exclusion could change the matching rule")
	}
	if got := lookups.Load(); got != before {
		t.Errorf("reload started %d DNS requests, want none", got-before)
	}
}
