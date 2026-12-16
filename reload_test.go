package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txthinking/socks5"

	"goProxy/internal/tray"
)

type reloadTestTray struct {
	start  func()
	quit   chan struct{}
	reload chan struct{}
	exit   sync.Once
}

func (tm *reloadTestTray) Start()                               { defer tm.Exit(); tm.start() }
func (tm *reloadTestTray) Exit()                                { tm.exit.Do(func() { close(tm.quit) }) }
func (tm *reloadTestTray) GetQuitChan() <-chan struct{}         { return tm.quit }
func (tm *reloadTestTray) GetReloadChan() <-chan struct{}       { return tm.reload }
func (*reloadTestTray) GetReloadRulesChan() <-chan struct{}     { return nil }
func (*reloadTestTray) GetOpenConfigChan() <-chan struct{}      { return nil }
func (*reloadTestTray) GetCheckUpdateChan() <-chan struct{}     { return nil }
func (*reloadTestTray) GetReportChan() <-chan tray.ReportPeriod { return nil }

func runReloadTest(t *testing.T, path string, exercise func(func()) error) {
	t.Helper()
	tm := &reloadTestTray{quit: make(chan struct{}), reload: make(chan struct{}, 1)}
	var checkErr error
	tm.start = func() { checkErr = exercise(func() { tm.reload <- struct{}{} }) }
	if err := runProxyWithTray(path, func() proxyTray { return tm }); err != nil {
		t.Fatal(err)
	}
	if checkErr != nil {
		t.Fatal(checkErr)
	}
}

func waitForReload(check func() bool) bool {
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-poll.C:
			if check() {
				return true
			}
		case <-deadline.C:
			return false
		}
	}
}

func writeReloadTestConfig(path, httpAddr, socksAddr, defaultRoute, localhostRoute, logFile string) error {
	contents := fmt.Sprintf(`defaultProxy: %s
proxies:
  direct: ""
  block: "#"
listenHttpAddr: %q
listenSocksAddr: %q
logLevel: info
logFile: %s
rules:
  - proxy: %s
    hosts: localhost
`, defaultRoute, httpAddr, socksAddr, logFile, localhostRoute)
	return os.WriteFile(path, []byte(contents), 0600)
}

func listenReloadTestTCP(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func freeReloadTestAddress(t *testing.T) string {
	t.Helper()
	listener := listenReloadTestTCP(t)
	defer listener.Close()
	return listener.Addr().String()
}

func httpReloadStatus(addr string) (int, error) {
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	response, err := client.Get("http://" + addr + "/")
	if err != nil {
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}

func checkSOCKS5Blocked(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		return fmt.Errorf("SOCKS5 negotiation at %s: %v, %v", addr, greeting, err)
	}
	if _, err := conn.Write([]byte{5, 1, 0, 1, 127, 0, 0, 1, 0, 9}); err != nil {
		return err
	}
	reply, err := socks5.NewReplyFrom(conn)
	if err != nil || reply.Rep != socks5.RepConnectionRefused {
		return fmt.Errorf("SOCKS5 request at %s was not blocked: %v, %v", addr, reply, err)
	}
	return nil
}

func checkTCPAddressesReleased(addrs ...string) error {
	for _, addr := range addrs {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("TCP address %s was not released: %w", addr, err)
		}
		listener.Close()
	}
	return nil
}

func TestFailedReloadKeepsOldListenersAndConfiguration(t *testing.T) {
	for _, failure := range []string{"HTTP", "SOCKS5 TCP", "SOCKS5 UDP", "SOCKS5 TCP with HTTP disabled"} {
		t.Run(failure, func(t *testing.T) {
			profile := t.TempDir()
			t.Setenv("PROFILE_PLACE", profile)
			path := filepath.Join(profile, "config.yaml")
			oldHTTP, oldSOCKS := freeReloadTestAddress(t), freeReloadTestAddress(t)
			if err := writeReloadTestConfig(path, oldHTTP, oldSOCKS, "block", "direct", "reload.log"); err != nil {
				t.Fatal(err)
			}
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			defer target.Close()
			_, port, err := net.SplitHostPort(target.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			targetAddr := net.JoinHostPort("localhost", port)

			var occupied string
			if failure == "SOCKS5 UDP" {
				conn, err := net.ListenPacket("udp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				occupied = conn.LocalAddr().String()
			} else {
				listener := listenReloadTestTCP(t)
				defer listener.Close()
				occupied = listener.Addr().String()
			}

			var newHTTP, newSOCKS string
			var released []string
			switch failure {
			case "HTTP":
				newHTTP = occupied
			case "SOCKS5 TCP with HTTP disabled":
				newSOCKS = occupied
			default:
				newHTTP, newSOCKS = freeReloadTestAddress(t), occupied
				released = append(released, newHTTP)
				if failure == "SOCKS5 UDP" {
					released = append(released, newSOCKS)
				}
			}

			runReloadTest(t, path, func(reload func()) error {
				tunnel, err := net.DialTimeout("tcp", oldHTTP, time.Second)
				if err != nil {
					return err
				}
				defer tunnel.Close()
				tunnel.SetDeadline(time.Now().Add(4 * time.Second))
				reader := bufio.NewReader(tunnel)
				if _, err := fmt.Fprintf(tunnel, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr); err != nil {
					return err
				}
				response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
				if err != nil || response.StatusCode != http.StatusOK {
					return fmt.Errorf("initial tunnel: %v, %v", response, err)
				}
				if err := writeReloadTestConfig(path, newHTTP, newSOCKS, "direct", "block", "replacement.log"); err != nil {
					return err
				}
				reload()
				if !waitForReload(func() bool {
					log, _ := os.ReadFile(filepath.Join(profile, "reload.log"))
					return strings.Contains(string(log), "Reload rejected:")
				}) {
					return fmt.Errorf("reload was not rejected using the old logger")
				}
				if _, err := fmt.Fprintf(tunnel, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr); err != nil {
					return err
				}
				response, err = http.ReadResponse(reader, nil)
				if err != nil || response.StatusCode != http.StatusNoContent {
					return fmt.Errorf("tunnel stopped after rejected reload: %v, %v", response, err)
				}
				response.Body.Close()
				if status, err := httpReloadStatus(oldHTTP); err != nil || status != http.StatusForbidden {
					return fmt.Errorf("old HTTP route after rejected reload: %d, %v", status, err)
				}
				if err := checkSOCKS5Blocked(oldSOCKS); err != nil {
					return err
				}
				return checkTCPAddressesReleased(released...)
			})
		})
	}
}

func TestSuccessfulReloadReplacesBothListenersAndRouting(t *testing.T) {
	profile := t.TempDir()
	t.Setenv("PROFILE_PLACE", profile)
	path := filepath.Join(profile, "config.yaml")
	oldHTTP, oldSOCKS := freeReloadTestAddress(t), freeReloadTestAddress(t)
	newHTTP, newSOCKS := freeReloadTestAddress(t), freeReloadTestAddress(t)
	if err := writeReloadTestConfig(path, oldHTTP, oldSOCKS, "direct", "direct", "direct.log"); err != nil {
		t.Fatal(err)
	}
	runReloadTest(t, path, func(reload func()) error {
		if err := writeReloadTestConfig(path, newHTTP, newSOCKS, "block", "block", "block.log"); err != nil {
			return err
		}
		reload()
		if !waitForReload(func() bool {
			status, err := httpReloadStatus(newHTTP)
			return err == nil && status == http.StatusForbidden && checkTCPAddressesReleased(oldHTTP, oldSOCKS) == nil
		}) {
			return fmt.Errorf("reload did not replace both listeners and apply the new route")
		}
		return checkSOCKS5Blocked(newSOCKS)
	})
	log, err := os.ReadFile(filepath.Join(profile, "block.log"))
	if err != nil || !strings.Contains(string(log), "Proxy server stopped") {
		t.Fatalf("successful reload did not apply the new log file: %q, %v", log, err)
	}
	if err := checkTCPAddressesReleased(oldHTTP, oldSOCKS, newHTTP, newSOCKS); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{oldSOCKS, newSOCKS} {
		conn, err := net.ListenPacket("udp", addr)
		if err != nil {
			t.Fatalf("UDP address %s was not released: %v", addr, err)
		}
		conn.Close()
	}
}
