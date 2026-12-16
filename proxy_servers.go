package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"

	"github.com/txthinking/socks5"
)

type runningHTTPServer struct {
	server      *http.Server
	listener    net.Listener
	close       sync.Once
	mu          sync.Mutex
	closed      bool
	connections map[*trackedHTTPConn]struct{}
}

type trackedHTTPListener struct {
	net.Listener
	owner *runningHTTPServer
}

func (l *trackedHTTPListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedHTTPConn{Conn: conn, owner: l.owner}
	l.owner.mu.Lock()
	defer l.owner.mu.Unlock()
	if l.owner.closed {
		conn.Close()
		return nil, net.ErrClosed
	}
	l.owner.connections[tracked] = struct{}{}
	return tracked, nil
}

// Track connection ownership beyond HTTP Hijack, which transfers CONNECT
// tunnels out of http.Server's normal shutdown bookkeeping.
type trackedHTTPConn struct {
	net.Conn
	owner *runningHTTPServer
}

func (c *trackedHTTPConn) Close() error {
	err := c.Conn.Close()
	c.owner.mu.Lock()
	delete(c.owner.connections, c)
	c.owner.mu.Unlock()
	return err
}

func (c *trackedHTTPConn) CloseWrite() error {
	if conn, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return conn.CloseWrite()
	}
	return fmt.Errorf("connection type %T does not support CloseWrite", c.Conn)
}

func (c *trackedHTTPConn) CloseRead() error {
	if conn, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return conn.CloseRead()
	}
	return nil
}

func bindHTTPProxyServer(addr string, handler http.Handler) (*runningHTTPServer, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen HTTP proxy on %s: %w", addr, err)
	}

	running := &runningHTTPServer{
		server:      &http.Server{Addr: addr, Handler: handler},
		connections: make(map[*trackedHTTPConn]struct{}),
	}
	running.listener = &trackedHTTPListener{Listener: listener, owner: running}
	return running, nil
}

func (s *runningHTTPServer) serve() <-chan error {
	serveErr := make(chan error, 1)
	go func() {
		err := s.server.Serve(s.listener)
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		serveErr <- err
		close(serveErr)
	}()

	return serveErr
}

func (s *runningHTTPServer) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.close.Do(func() {
		s.mu.Lock()
		s.closed = true
		connections := make([]*trackedHTTPConn, 0, len(s.connections))
		for conn := range s.connections {
			connections = append(connections, conn)
		}
		s.mu.Unlock()
		for _, conn := range connections {
			conn.Close()
		}
		listenerErr := s.listener.Close()
		if errors.Is(listenerErr, net.ErrClosed) {
			listenerErr = nil
		}
		serverErr := s.server.Close()
		if errors.Is(serverErr, http.ErrServerClosed) || errors.Is(serverErr, net.ErrClosed) {
			serverErr = nil
		}
		closeErr = errors.Join(listenerErr, serverErr)
	})
	return closeErr
}

type runningSOCKS5Server struct {
	server      *socks5.Server
	tcpListener *net.TCPListener
	udpConn     *net.UDPConn
	close       sync.Once
	mu          sync.Mutex
	connections map[*net.TCPConn]struct{}
	closed      bool
}

func bindSOCKS5ProxyServer(addr string, handler socks5.Handler) (*runningSOCKS5Server, error) {
	server, err := socks5.NewClassicServer(addr, "", "", "", 30, 30)
	if err != nil {
		return nil, fmt.Errorf("initialize SOCKS5 proxy on %s: %w", addr, err)
	}
	if handler == nil {
		handler = &socks5.DefaultHandle{}
	}
	server.Handle = handler

	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("resolve SOCKS5 TCP address %s: %w", addr, err)
	}
	tcpListener, err := net.ListenTCP("tcp", tcpAddr)
	if err != nil {
		return nil, fmt.Errorf("listen SOCKS5 TCP on %s: %w", addr, err)
	}

	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		_ = tcpListener.Close()
		return nil, fmt.Errorf("resolve SOCKS5 UDP address %s: %w", addr, err)
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		_ = tcpListener.Close()
		return nil, fmt.Errorf("listen SOCKS5 UDP on %s: %w", addr, err)
	}
	server.UDPConn = udpConn

	return &runningSOCKS5Server{
		server:      server,
		tcpListener: tcpListener,
		udpConn:     udpConn,
		connections: make(map[*net.TCPConn]struct{}),
	}, nil
}

func (s *runningSOCKS5Server) serve() <-chan error {
	rawErrors := make(chan error, 2)
	serveErr := make(chan error, 1)

	go func() {
		err := s.serveTCP()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			_ = s.Close()
		} else {
			err = nil
		}
		rawErrors <- err
	}()
	go func() {
		err := s.serveUDP()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			_ = s.Close()
		} else {
			err = nil
		}
		rawErrors <- err
	}()
	go func() {
		firstErr := <-rawErrors
		secondErr := <-rawErrors
		serveErr <- errors.Join(firstErr, secondErr)
		close(serveErr)
	}()

	return serveErr
}

func (s *runningSOCKS5Server) serveTCP() error {
	for {
		conn, err := s.tcpListener.AcceptTCP()
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			return net.ErrClosed
		}
		s.connections[conn] = struct{}{}
		s.mu.Unlock()
		go s.handleTCPConnection(conn)
	}
}

func (s *runningSOCKS5Server) handleTCPConnection(conn *net.TCPConn) {
	defer func() {
		conn.Close()
		s.mu.Lock()
		delete(s.connections, conn)
		s.mu.Unlock()
	}()
	if err := s.server.Negotiate(conn); err != nil {
		log.Printf("SOCKS5 negotiation error: %v", err)
		return
	}
	request, err := s.server.GetRequest(conn)
	if err != nil {
		log.Printf("SOCKS5 request error: %v", err)
		return
	}
	if err := s.server.Handle.TCPHandle(s.server, conn, request); err != nil {
		log.Printf("SOCKS5 TCP handler error: %v", err)
	}
}

func (s *runningSOCKS5Server) serveUDP() error {
	for {
		buffer := make([]byte, 65507)
		n, addr, err := s.udpConn.ReadFromUDP(buffer)
		if err != nil {
			return err
		}
		packet := append([]byte(nil), buffer[:n]...)
		go s.handleUDPDatagram(addr, packet)
	}
}

func (s *runningSOCKS5Server) handleUDPDatagram(addr *net.UDPAddr, packet []byte) {
	datagram, err := socks5.NewDatagramFromBytes(packet)
	if err != nil {
		log.Printf("SOCKS5 UDP datagram error: %v", err)
		return
	}
	if datagram.Frag != 0x00 {
		log.Printf("SOCKS5 UDP fragmented datagram ignored: %d", datagram.Frag)
		return
	}
	if err := s.server.Handle.UDPHandle(s.server, addr, datagram); err != nil {
		log.Printf("SOCKS5 UDP handler error: %v", err)
	}
}

func (s *runningSOCKS5Server) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.close.Do(func() {
		s.mu.Lock()
		s.closed = true
		connections := make([]*net.TCPConn, 0, len(s.connections))
		for conn := range s.connections {
			connections = append(connections, conn)
		}
		s.mu.Unlock()
		for _, conn := range connections {
			conn.Close()
		}
		tcpErr := s.tcpListener.Close()
		if errors.Is(tcpErr, net.ErrClosed) {
			tcpErr = nil
		}
		udpErr := s.udpConn.Close()
		if errors.Is(udpErr, net.ErrClosed) {
			udpErr = nil
		}
		var handlerErr error
		if closer, ok := s.server.Handle.(interface{ Close() error }); ok {
			handlerErr = closer.Close()
		}
		closeErr = errors.Join(tcpErr, udpErr, handlerErr)
	})
	return closeErr
}
