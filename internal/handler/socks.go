package handler

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"time"

	"goProxy/internal/cache"
	"goProxy/internal/logging"

	"github.com/txthinking/socks5"
)

var bufferPool = sync.Pool{
	New: func() interface{} {
		return make([]byte, 128*1024)
	},
}

type SocksHandler struct {
	ph         *ProxyHandler
	logger     *logging.Logger
	udpManager *UDPSessionManager
	ctx        context.Context
	cancel     context.CancelFunc
}

func NewSocksHandler(ph *ProxyHandler) *SocksHandler {
	ctx, cancel := context.WithCancel(context.Background())
	return &SocksHandler{
		ph:         ph,
		logger:     ph.logger,
		udpManager: NewUDPSessionManager(1 * time.Minute),
		ctx:        ctx,
		cancel:     cancel,
	}
}

func (s *SocksHandler) Close() error {
	s.cancel()
	return s.udpManager.Close()
}

func (s *SocksHandler) TCPHandle(server *socks5.Server, conn *net.TCPConn, r *socks5.Request) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.ph.mu.RLock()
	currentDecision := s.ph.decision
	s.ph.mu.RUnlock()

	localAddr := conn.LocalAddr().(*net.TCPAddr)

	var atyp byte
	var ip []byte

	if localAddr.IP.To4() != nil {
		atyp = socks5.ATYPIPv4
		ip = localAddr.IP.To4()
	} else {
		atyp = socks5.ATYPIPv6
		ip = localAddr.IP.To16()
	}

	if r.Cmd == socks5.CmdUDP {
		uaddr, err := net.ResolveUDPAddr("udp", server.UDPConn.LocalAddr().String())
		if err != nil {
			return err
		}

		port := []byte{byte(uaddr.Port >> 8), byte(uaddr.Port & 0xff)}

		rep := socks5.NewReply(socks5.RepSuccess, atyp, ip, port)

		if _, err := rep.WriteTo(conn); err != nil {
			return err
		}

		b := make([]byte, 1)
		for {
			_, err := conn.Read(b)
			if err != nil {
				return nil
			}
		}
	}

	targetHost := r.Address()
	target, _, _ := net.SplitHostPort(targetHost)

	proxyURL, decision, err := currentDecision.GetProxyForHost(target)
	if err != nil {
		s.logger.Error("SOCKS5 Decision Error: %v", err)
		rep := socks5.NewReply(socks5.RepHostUnreachable, atyp, ip, []byte{0, 0})
		rep.WriteTo(conn)
		return err
	}

	if proxyURL == "#" {
		s.logger.Info("SOCKS5 Blocked: %s (rule: %s)", target, decision.RuleName)
		rep := socks5.NewReply(socks5.RepConnectionRefused, atyp, ip, []byte{0, 0})
		rep.WriteTo(conn)
		return nil
	}

	if proxyURL == "" {
		s.logger.Info("SOCKS5 Direct: %s (rule: %s)", target, decision.RuleName)
	} else {
		s.logger.Info("SOCKS5 Proxy: %s via %s (rule: %s)", target, decision.Proxy, decision.RuleName)
	}

	ctx := context.WithValue(s.ctx, requestRouteContextKey, requestRoute{currentDecision, target, proxyURL})
	var client net.Conn = conn
	ctx = context.WithValue(ctx, tunnelClientContextKey, &client)
	remote, err := s.ph.dialContext(ctx, "tcp", targetHost)
	if err != nil {
		s.logger.Error("SOCKS5 Dial Error (%s): %v", target, err)
		rep := socks5.NewReply(socks5.RepServerFailure, atyp, ip, []byte{0, 0})
		rep.WriteTo(conn)
		return err
	}
	defer remote.Close()

	rep := socks5.NewReply(socks5.RepSuccess, atyp, ip, []byte{0, 0})
	if _, err := rep.WriteTo(conn); err != nil {
		s.logger.Error("SOCKS5: Error writing reply: %v", err)
		return err
	}

	return proxyTCPConnections(conn, remote)
}

func proxyTCPConnections(left, right net.Conn) error {
	errCh := make(chan error, 2)

	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			right.Close()
			left.Close()
		})
	}

	halfClose := func(dst, src net.Conn) bool {
		closeWriter, ok := dst.(interface{ CloseWrite() error })
		if !ok || closeWriter.CloseWrite() != nil {
			return false
		}
		if closeReader, ok := src.(interface{ CloseRead() error }); ok {
			_ = closeReader.CloseRead()
		}
		return true
	}

	copyDir := func(dst, src net.Conn) {
		buf := bufferPool.Get().([]byte)
		defer bufferPool.Put(buf)

		_, err := io.CopyBuffer(dst, src, buf)
		if err != nil || !halfClose(dst, src) {
			closeBoth()
		}
		errCh <- err
	}

	go copyDir(right, left)
	go copyDir(left, right)

	var firstErr error
	for range 2 {
		if err := <-errCh; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *SocksHandler) UDPHandle(server *socks5.Server, addr *net.UDPAddr, d *socks5.Datagram) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.ph.mu.RLock()
	currentDecision := s.ph.decision
	s.ph.mu.RUnlock()

	targetHost := d.Address()
	target, port, _ := net.SplitHostPort(targetHost)

	proxyURL, decision, err := currentDecision.GetProxyForHost(target)
	if err != nil {
		s.logger.Error("SOCKS5 UDP Decision Error: %v", err)
		return nil
	}

	if proxyURL == "#" {
		s.logger.Info("SOCKS5 UDP Blocked: %s", target)
		return nil
	}

	route, parsedProxyURL := udpRouteFor(currentDecision, proxyURL)
	if proxyURL != "" && parsedProxyURL == nil {
		s.logger.Warn("UDP Associate only supports SOCKS5 upstream. Falling back to direct for %s", target)
	}
	// The same client and destination can select a different route after a
	// reload or DNS-dependent rule change. Never reuse a session from another
	// upstream or direct-connection binding.
	clientKey := addr.String() + "->" + targetHost + "\x00" + route.proxyURL + "\x00" + route.dns.Server + "\x00" + route.dns.SourceIPv4 + "\x00" + route.dns.SourceIPv6

	dial := func() (net.Conn, error) {
		if parsedProxyURL == nil {
			s.logger.Info("SOCKS5 UDP Direct: %s (rule: %s)", target, decision.RuleName)
			return dialUDPDirect(s.ctx, currentDecision.cache, target, port, route.dns)
		}
		s.logger.Info("SOCKS5 UDP Proxy: %s via %s (rule: %s)", target, decision.Proxy, decision.RuleName)
		upstreamDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		return dialUDPUpstream(s.ctx, parsedProxyURL, targetHost, upstreamDialer.DialContext)
	}
	destination := routedDestination{host: destinationHost(target), udp: true}
	session, err := s.udpManager.GetOrCreate(clientKey, func() (net.Conn, error) {
		return s.ph.openRoutedConnection(s.ctx, currentDecision, destination, route, nil, dial)
	})
	if err != nil {
		return fmt.Errorf("dial SOCKS5 UDP destination %s: %w", targetHost, err)
	}

	upstreamConn, sessionOpen := session.conn()
	if !sessionOpen {
		return fmt.Errorf("SOCKS5 UDP session closed during use")
	}
	session.startListener(func() {
		go s.listenUpstreamUDP(server, addr, targetHost, session, clientKey)
	})

	if err := upstreamConn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		s.udpManager.Delete(clientKey, session)
		return err
	}
	_, err = upstreamConn.Write(d.Data)
	if err != nil {
		s.logger.Debug("SOCKS5 UDP Write Error: %v", err)
		s.udpManager.Delete(clientKey, session)
	}
	return err
}

func dialUDPDirect(ctx context.Context, cacheManager *cache.CacheManager, target, port string, dns cache.ExternalDNSOptions) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var dialer net.Dialer
	if dns == (cache.ExternalDNSOptions{}) {
		return dialer.DialContext(ctx, "udp", net.JoinHostPort(target, port))
	}
	ips, err := cacheManager.ResolveExternalHostContext(ctx, target, dns)
	if err != nil {
		return nil, err
	}
	targetIP, sourceIP := getTargetAndSourceIp(ips, dns.SourceIPv4, dns.SourceIPv6)
	if targetIP == nil {
		return nil, fmt.Errorf("no IP addresses for %s are compatible with the configured source IPs", target)
	}
	if sourceIP != "" {
		source, err := parseSourceIP(sourceIP, targetIP.To4() != nil)
		if err != nil {
			return nil, err
		}
		dialer.LocalAddr = &net.UDPAddr{IP: source}
	}
	return dialer.DialContext(ctx, "udp", net.JoinHostPort(targetIP.String(), port))
}

func dialUDPUpstream(ctx context.Context, proxyURL *url.URL, target string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	proxyAddr, err := socks5ProxyAddress(proxyURL)
	if err != nil {
		return nil, err
	}
	user, pass := "", ""
	if proxyURL.User != nil {
		user = proxyURL.User.Username()
		pass, _ = proxyURL.User.Password()
	}
	client, err := socks5.NewClient(proxyAddr, user, pass, 30, 0)
	if err != nil {
		return nil, err
	}

	// Client.Dial clones its receiver and does not close sockets on handshake
	// failure. Track the native sockets through per-client dial hooks so every
	// error path can release them, including failure to create the UDP relay.
	type handshakeConnection struct {
		conn     net.Conn
		stop     func() bool
		canceled chan struct{}
	}
	var connections []handshakeConnection
	nativeDial := func(network, _ string, remote string) (net.Conn, error) {
		conn, err := dial(dialCtx, network, remote)
		if conn != nil {
			canceled := make(chan struct{})
			stop := context.AfterFunc(dialCtx, func() {
				conn.Close()
				close(canceled)
			})
			connections = append(connections, handshakeConnection{conn, stop, canceled})
		}
		return conn, err
	}
	client.DialTCP = nativeDial
	client.DialUDP = nativeDial
	conn, err := client.Dial("udp", target)
	// Stop and join cancellation callbacks before handing successful sockets
	// to the session owner; canceling the handshake must not close that session.
	for _, connection := range connections {
		if !connection.stop() {
			<-connection.canceled
		}
	}
	if ctxErr := dialCtx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		for _, connection := range connections {
			connection.conn.Close()
		}
		return nil, err
	}
	return conn, nil
}

func (s *SocksHandler) listenUpstreamUDP(server *socks5.Server, clientAddr *net.UDPAddr, target string, session *UDPSession, clientKey string) {
	defer s.udpManager.Delete(clientKey, session)

	upstream, ok := session.conn()
	if !ok {
		return
	}

	buf := make([]byte, 65507)
	atyp, dstIP, dstPort, err := socks5.ParseAddress(target)
	if err != nil {
		s.logger.Error("UDP Parse Address Error: %v", err)
		return
	}

	// Closing an expired session interrupts this read, even for one-way traffic.
	for {
		n, err := upstream.Read(buf)
		if err != nil {
			return
		}
		if !session.touch() {
			return
		}

		resp := socks5.NewDatagram(atyp, dstIP, dstPort, buf[:n])
		_, err = server.UDPConn.WriteToUDP(resp.Bytes(), clientAddr)
		if err != nil {
			s.logger.Debug("UDP Client Write Error: %v", err)
			return
		}
	}
}
