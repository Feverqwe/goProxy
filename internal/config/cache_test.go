package config

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"goProxy/internal/logging"
)

func TestInterruptedRuleDownloadPreservesCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		fmt.Fprint(w, "partial")
	}))
	defer server.Close()
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			cacheFile := filepath.Join(t.TempDir(), "rules.txt")
			if cached {
				if err := os.WriteFile(cacheFile, []byte("old rules"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cacheFile+".updated_at", []byte("123"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			logger := logging.NewLogger(&ProxyConfig{})
			t.Cleanup(func() { logger.Close() })
			path, err := downloadWithClient(server.URL, cacheFile, server.Client(), logger)
			if cached {
				if err != nil || path != cacheFile {
					t.Fatalf("download = %q, %v; want cached file", path, err)
				}
				contents, err := os.ReadFile(cacheFile)
				if err != nil || string(contents) != "old rules" {
					t.Fatalf("cache = %q, %v; want old rules", contents, err)
				}
				timestamp, err := os.ReadFile(cacheFile + ".updated_at")
				if err != nil || string(timestamp) != "123" {
					t.Fatalf("timestamp = %q, %v; want unchanged", timestamp, err)
				}
			} else if err == nil {
				t.Fatal("incomplete download without cache succeeded")
			}
			temporary, err := filepath.Glob(cacheFile + ".tmp*")
			if err != nil || len(temporary) != 0 {
				t.Fatalf("leftover temporary files = %v, %v", temporary, err)
			}
		})
	}
}
