package handler

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/txthinking/socks5"
)

type udpReadObserver struct {
	net.Conn
	readStarted  chan struct{}
	readDeadline time.Time
}

func (c *udpReadObserver) Read(p []byte) (int, error) {
	close(c.readStarted)
	return c.Conn.Read(p)
}

func (c *udpReadObserver) SetReadDeadline(deadline time.Time) error {
	c.readDeadline = deadline
	return c.Conn.SetReadDeadline(deadline)
}

func TestUDPRelayReadUsesSessionIdleTimeout(t *testing.T) {
	manager := NewUDPSessionManager(time.Minute)
	defer manager.Close()
	conn, peer := net.Pipe()
	defer peer.Close()
	observed := &udpReadObserver{Conn: conn, readStarted: make(chan struct{})}
	const key = "client->target"
	session, err := manager.GetOrCreate(key, func() (net.Conn, error) { return observed, nil })
	if err != nil {
		t.Fatal(err)
	}

	socks := &SocksHandler{udpManager: manager}
	done := make(chan struct{})
	go func() {
		defer close(done)
		socks.listenUpstreamUDP(&socks5.Server{}, nil, "127.0.0.1:1234", session, key)
	}()
	select {
	case <-observed.readStarted:
	case <-time.After(time.Second):
		t.Fatal("relay did not begin reading")
	}
	if !observed.readDeadline.IsZero() {
		t.Error("relay set a separate timeout for reading responses")
	}

	if _, ok := manager.Get(key); !ok {
		t.Fatal("outgoing activity could not reuse the session")
	}
	now := time.Now()
	if session.closeIfExpired(now, time.Minute) {
		t.Fatal("outgoing activity did not keep the session open")
	}
	if !session.closeIfExpired(now.Add(time.Minute+time.Second), time.Minute) {
		t.Fatal("idle session stayed open")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("closing the idle session did not unblock the relay")
	}
}

func TestUDPSessionActivityIsConcurrentSafe(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	session := newUDPSession(conn)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1_000 {
				if !session.touch() {
					return
				}
				_, _ = session.conn()
			}
		}()
	}
	wg.Wait()

	if session.closeIfExpired(time.Now(), time.Minute) {
		t.Fatal("freshly touched session was closed as expired")
	}
	session.mu.Lock()
	session.lastActive = time.Now().Add(-2 * time.Minute)
	session.mu.Unlock()
	if !session.closeIfExpired(time.Now(), time.Minute) {
		t.Fatal("old session was not closed")
	}
	if session.touch() {
		t.Fatal("closed session became active again")
	}
	if _, ok := session.conn(); ok {
		t.Fatal("closed session exposed its connection")
	}
}

func TestUDPSessionManagerGetOrCreateIsAtomic(t *testing.T) {
	manager := NewUDPSessionManager(time.Minute)
	t.Cleanup(func() { _ = manager.Close() })

	const workers = 16
	results := make(chan *UDPSession, workers)
	start := make(chan struct{})
	var createCount atomic.Int32
	var peersMu sync.Mutex
	var peers []net.Conn
	createConn := func() (net.Conn, error) {
		createCount.Add(1)
		conn, peer := net.Pipe()
		peersMu.Lock()
		peers = append(peers, peer)
		peersMu.Unlock()
		return conn, nil
	}

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			session, err := manager.GetOrCreate("client->target", createConn)
			if err != nil {
				t.Errorf("GetOrCreate: %v", err)
				return
			}
			results <- session
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	defer func() {
		for _, peer := range peers {
			peer.Close()
		}
	}()

	if got := createCount.Load(); got != 1 {
		t.Fatalf("connection creations = %d, want 1", got)
	}
	var winner *UDPSession
	for session := range results {
		if winner == nil {
			winner = session
		}
		if session != winner {
			t.Fatal("concurrent GetOrCreate returned different sessions")
		}
	}
	current, ok := manager.Get("client->target")
	if !ok || current != winner {
		t.Fatal("manager did not retain the single winning session")
	}
	manager.Delete("client->target", winner)
	if _, ok := manager.Get("client->target"); ok {
		t.Fatal("deleted session is still available")
	}
}

func TestUDPSessionManagerStaleDeleteKeepsReplacement(t *testing.T) {
	manager := NewUDPSessionManager(time.Minute)
	t.Cleanup(func() { _ = manager.Close() })

	oldConn, oldPeer := net.Pipe()
	defer oldPeer.Close()
	oldSession, err := manager.GetOrCreate("client->target", func() (net.Conn, error) { return oldConn, nil })
	if err != nil {
		t.Fatal(err)
	}
	manager.Delete("client->target", oldSession)

	newConn, newPeer := net.Pipe()
	defer newPeer.Close()
	replacement, err := manager.GetOrCreate("client->target", func() (net.Conn, error) { return newConn, nil })
	if err != nil {
		t.Fatal(err)
	}

	manager.Delete("client->target", oldSession)
	current, ok := manager.Get("client->target")
	if !ok || current != replacement {
		t.Fatal("deleting an old session removed its replacement")
	}
	manager.Delete("client->target", replacement)
}

func TestUDPSessionListenerStartsOnce(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	session := newUDPSession(conn)
	defer session.close()

	var starts atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.startListener(func() {
				starts.Add(1)
			})
		}()
	}
	wg.Wait()

	if got := starts.Load(); got != 1 {
		t.Fatalf("listener starts = %d, want 1", got)
	}
}
