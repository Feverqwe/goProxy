package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"goProxy/internal/cache"
)

func TestNegatedExternalListsKeepAlreadyNegatedEntries(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"hosts.txt": "plain.example.test\n!negative.example.test\n*.suffix.example.test\n!*.already.example.test\napi.*.example.test\n!service.*.example.test\n",
		"ips.txt":   "127.0.0.1\n!127.0.0.2\n10.0.0.0/8\n!192.0.2.0/24\n",
		"config.yaml": `defaultProxy: direct
proxies:
  direct: ""
  block: "#"
logLevel: none
rules:
  - proxy: block
    hosts: |
      *.example.test
      !./hosts.txt
    ips: "!./ips.txt"
`,
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := LoadConfig(filepath.Join(dir, "config.yaml"), cache.NewCacheManager(), nil, true, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.GetLogger().Close()
	rule := cfg.Rules[0]
	for _, host := range []string{"plain.example.test", "negative.example.test", "suffix.example.test", "sub.suffix.example.test", "already.example.test", "sub.already.example.test"} {
		positive, negative := rule.MatchIndexedHost(host)
		if !positive || !negative {
			t.Errorf("match(%q) = (%v, %v), want positive match excluded by the list", host, positive, negative)
		}
	}
	wantHosts := []string{"!api.*.example.test", "!service.*.example.test"}
	if !reflect.DeepEqual(rule.GetParsedHosts(), wantHosts) {
		t.Errorf("host fallback rules = %q, want %q", rule.GetParsedHosts(), wantHosts)
	}
	wantIPs := []string{"!127.0.0.1", "!127.0.0.2", "!10.0.0.0/8", "!192.0.2.0/24"}
	if !reflect.DeepEqual(rule.GetParsedIps(), wantIPs) {
		t.Errorf("IP exclusions = %q, want %q", rule.GetParsedIps(), wantIPs)
	}
}
