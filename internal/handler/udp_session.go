package handler

import (
	"maps"
	"net"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type UDPSession struct {
	RemoteConn net.Conn
	mu         sync.Mutex
	lastActive time.Time
	closed     bool
	listenOnce sync.Once
}

type UDPSessionManager struct {
	// mu owns the session map and shutdown state; create serializes dialing per key.
	sessions map[string]*UDPSession
	ttl      time.Duration
	create   singleflight.Group
	mu       sync.Mutex
	closed   bool
	stop     chan struct{}
	done     chan struct{}
	close    sync.Once
}

func NewUDPSessionManager(ttl time.Duration) *UDPSessionManager {
	if ttl <= 0 {
		ttl = time.Minute
	}
	m := &UDPSessionManager{
		sessions: make(map[string]*UDPSession),
		ttl:      ttl,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}

	go m.cleanup()
	return m
}

func (m *UDPSessionManager) Get(clientAddr string) (*UDPSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false
	}
	if session := m.sessions[clientAddr]; session != nil && session.touch() {
		return session, true
	}
	delete(m.sessions, clientAddr)
	return nil, false
}

func (m *UDPSessionManager) GetOrCreate(clientAddr string, createConn func() (net.Conn, error)) (*UDPSession, error) {
	for {
		if session, ok := m.Get(clientAddr); ok {
			return session, nil
		}

		value, err, _ := m.create.Do(clientAddr, func() (any, error) {
			if session, ok := m.Get(clientAddr); ok {
				return session, nil
			}
			m.mu.Lock()
			closed := m.closed
			m.mu.Unlock()
			if closed {
				return nil, net.ErrClosed
			}
			conn, err := createConn()
			if err != nil {
				return nil, err
			}
			session := newUDPSession(conn)
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				session.close()
				return nil, net.ErrClosed
			}
			m.sessions[clientAddr] = session
			m.mu.Unlock()
			return session, nil
		})
		if err != nil {
			return nil, err
		}

		session := value.(*UDPSession)
		if session.touch() {
			return session, nil
		}
		m.Delete(clientAddr, session)
	}
}

func newUDPSession(conn net.Conn) *UDPSession {
	return &UDPSession{
		RemoteConn: conn,
		lastActive: time.Now(),
	}
}

func (s *UDPSession) touch() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isOpen() {
		return false
	}
	s.lastActive = time.Now()
	return true
}

func (s *UDPSession) conn() (net.Conn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isOpen() {
		return nil, false
	}
	return s.RemoteConn, true
}

// isOpen is called under the session mutex. Reload can also invalidate the socket.
func (s *UDPSession) isOpen() bool {
	tracked, ok := s.RemoteConn.(*routedConn)
	return !s.closed && (!ok || !tracked.closed.Load())
}

func (s *UDPSession) startListener(start func()) {
	s.listenOnce.Do(start)
}

func (s *UDPSession) close() bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.closed = true
	conn := s.RemoteConn
	s.mu.Unlock()

	conn.Close()
	return true
}

func (s *UDPSession) closeIfExpired(now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	if s.closed || now.Sub(s.lastActive) <= ttl {
		s.mu.Unlock()
		return false
	}
	s.closed = true
	conn := s.RemoteConn
	s.mu.Unlock()

	conn.Close()
	return true
}

func (m *UDPSessionManager) Delete(clientAddr string, session *UDPSession) {
	m.mu.Lock()
	if m.sessions[clientAddr] == session {
		delete(m.sessions, clientAddr)
	}
	m.mu.Unlock()
	session.close()
}

func (m *UDPSessionManager) cleanup() {
	defer close(m.done)
	interval := max(m.ttl/2, time.Nanosecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-ticker.C:
			m.mu.Lock()
			sessions := maps.Clone(m.sessions)
			m.mu.Unlock()
			for key, session := range sessions {
				if session.closeIfExpired(now, m.ttl) {
					m.Delete(key, session)
				}
			}
		}
	}
}

func (m *UDPSessionManager) Close() error {
	m.close.Do(func() {
		m.mu.Lock()
		m.closed = true
		close(m.stop)
		sessions := m.sessions
		m.sessions = nil
		m.mu.Unlock()
		for _, session := range sessions {
			session.close()
		}
		<-m.done
	})
	return nil
}
