package config

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goProxy/internal/cache"
	"goProxy/internal/logging"

	"gopkg.in/yaml.v3"
)

func TestLoadConfigDoesNotCreateDefaultsAfterStatFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PROFILE_PLACE", dir)
	schemaPath := filepath.Join(dir, configSchemaFilename)
	if err := os.WriteFile(schemaPath, []byte("existing schema"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, strings.Repeat("x", 300)+".yaml")
	_, statErr := os.Stat(configPath)
	var pathErr *os.PathError
	if !errors.As(statErr, &pathErr) || os.IsNotExist(statErr) {
		t.Fatalf("fixture did not produce a non-ENOENT stat failure: %v", statErr)
	}
	_, err := LoadConfig(configPath, cache.NewCacheManager(), nil, true, nil, false)
	if !errors.Is(err, pathErr.Err) {
		t.Errorf("LoadConfig error = %v; want original stat error %v", err, pathErr.Err)
	}
	schema, err := os.ReadFile(schemaPath)
	if err != nil || string(schema) != "existing schema" {
		t.Fatalf("schema was overwritten after failed config access (read error: %v)", err)
	}
}

func TestReloadRejectsUndefinedRoutesBeforeSideEffects(t *testing.T) {
	for _, tt := range []struct {
		name, defaultProxy, ruleProxy string
		proxies                       map[string]string
	}{
		{"unknown default", "missing", "direct", map[string]string{"direct": ""}},
		{"unknown rule route", "direct", "missing", map[string]string{"direct": ""}},
		{"missing proxies", "direct", "direct", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PROFILE_PLACE", dir)
			path := filepath.Join(dir, "config.yaml")
			initial := "defaultProxy: direct\nproxies:\n  direct: ''\nlogLevel: none\n"
			if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path, cache.NewCacheManager(), nil, true, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.GetLogger().Close()
			invalid := &ProxyConfig{
				DefaultProxy: tt.defaultProxy, Proxies: tt.proxies, LogLevel: "debug",
				Rules: []RuleConfig{{Proxy: tt.ruleProxy, RuleBaseConfig: RuleBaseConfig{ExternalRule: "http://rules.invalid/list.yaml"}}},
			}
			contents, err := yaml.Marshal(invalid)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, contents, 0600); err != nil {
				t.Fatal(err)
			}
			clientRequested := false
			_, err = cfg.ReloadConfig(func(string) (*http.Client, error) {
				clientRequested = true
				return nil, errors.New("test client unavailable")
			}, true)
			if err == nil {
				t.Error("reload accepted an undefined route")
			}
			if clientRequested {
				t.Error("invalid config started loading external rules")
			}
			if cfg.GetLogger().ShouldLog(logging.LogLevelDebug) {
				t.Error("invalid config reconfigured the current logger")
			}
		})
	}
}
