package handler

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"goProxy/internal/cache"
)

const requestRouteContextKey contextKey = "requestRoute"
const tunnelClientContextKey contextKey = "tunnelClient"

var errRouteChanged = errors.New("connection route changed during configuration reload")

type outgoingRoute struct {
	proxyURL string
	dns      cache.ExternalDNSOptions
}

func routeFor(decision *ProxyDecision, proxyURL string) outgoingRoute {
	route := outgoingRoute{proxyURL: proxyURL}
	if proxyURL == "" {
		route.dns = cache.ExternalDNSOptions{
			Server:     decision.config.ExternalDns,
			SourceIPv4: decision.config.ExternalIp4,
			SourceIPv6: decision.config.ExternalIp6,
		}
	}
	return route
}

type routedDestination struct {
	host string
	udp  bool
}

type requestRoute struct {
	decision *ProxyDecision
	host     string
	proxyURL string
}

func destinationHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(address)), ".")
}

type routedConn struct {
	net.Conn
	owner       *ProxyHandler
	destination routedDestination
	route       outgoingRoute
	client      net.Conn
	closeOnce   sync.Once
	closeErr    error
	closed      atomic.Bool
}

func (c *routedConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.closeErr = c.Conn.Close()
		c.owner.mu.Lock()
		delete(c.owner.connections, c)
		c.owner.mu.Unlock()
	})
	return c.closeErr
}

func (c *routedConn) CloseWrite() error {
	if conn, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return conn.CloseWrite()
	}
	return c.Close()
}

func (c *routedConn) CloseRead() error {
	if conn, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return conn.CloseRead()
	}
	return nil
}

func (p *ProxyHandler) checkRoute(ctx context.Context, decision *ProxyDecision, destination routedDestination, route outgoingRoute) (*ProxyDecision, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.RLock()
		current, updateDone := p.decision, p.routeUpdateDone
		p.mu.RUnlock()
		if updateDone != nil {
			select {
			case <-updateDone:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if current != decision && !destination.usesRoute(current, route) {
			return nil, errRouteChanged
		}
		return current, ctx.Err()
	}
}

func (p *ProxyHandler) openRoutedConnection(ctx context.Context, decision *ProxyDecision, destination routedDestination, route outgoingRoute, client net.Conn, dial func() (net.Conn, error)) (net.Conn, error) {
	if _, err := p.checkRoute(ctx, decision, destination, route); err != nil {
		return nil, err
	}
	conn, err := dial()
	if err != nil {
		return nil, err
	}
	// A reload can also happen while the dial or handshake is in flight.
	return p.registerConnection(ctx, conn, decision, destination, route, client)
}

func (p *ProxyHandler) registerConnection(ctx context.Context, conn net.Conn, decision *ProxyDecision, destination routedDestination, route outgoingRoute, client net.Conn) (net.Conn, error) {
	tracked := &routedConn{Conn: conn, owner: p, destination: destination, route: route, client: client}
	for {
		current, err := p.checkRoute(ctx, decision, destination, route)
		if err != nil {
			conn.Close()
			return nil, err
		}
		p.mu.Lock()
		if p.decision != current || p.routeUpdateDone != nil {
			p.mu.Unlock()
			continue
		}
		err = ctx.Err()
		if err == nil {
			p.connections[tracked] = struct{}{}
		}
		p.mu.Unlock()
		if err != nil {
			conn.Close()
			return nil, err
		}
		return tracked, nil
	}
}

func (d routedDestination) usesRoute(decision *ProxyDecision, route outgoingRoute) bool {
	proxyURL, known := decision.cachedProxyForHost(d.host)
	if !known || proxyURL == "#" {
		return false
	}
	if d.udp {
		effective, _ := udpRouteFor(decision, proxyURL)
		return effective == route
	}
	return routeFor(decision, proxyURL) == route
}

func udpRouteFor(decision *ProxyDecision, proxyURL string) (outgoingRoute, *url.URL) {
	if proxyURL == "" {
		return routeFor(decision, proxyURL), nil
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil || (parsed.Scheme != "socks5" && parsed.Scheme != "socks5h") {
		// UDP falls back to the default direct path for other upstream schemes.
		return outgoingRoute{}, nil
	}
	return routeFor(decision, proxyURL), parsed
}

func (p *ProxyHandler) replaceDecision(decision *ProxyDecision) {
	p.routeUpdate.Lock()
	defer p.routeUpdate.Unlock()

	p.mu.Lock()
	p.routeUpdateDone = make(chan struct{})
	connections := make([]*routedConn, 0, len(p.connections))
	for conn := range p.connections {
		connections = append(connections, conn)
	}
	p.mu.Unlock()

	// Recheck the established routes using only cached DNS answers.
	type routeMatch struct {
		destination routedDestination
		route       outgoingRoute
	}
	checked := make(map[routeMatch]bool)
	var changed []*routedConn
	for _, conn := range connections {
		key := routeMatch{conn.destination, conn.route}
		keep, ok := checked[key]
		if !ok {
			keep = conn.destination.usesRoute(decision, conn.route)
			checked[key] = keep
		}
		if !keep {
			changed = append(changed, conn)
		}
	}

	for _, conn := range changed {
		if conn.client != nil {
			conn.client.Close()
		}
		conn.Close()
	}

	p.mu.Lock()
	p.decision = decision
	close(p.routeUpdateDone)
	p.routeUpdateDone = nil
	p.mu.Unlock()
}
