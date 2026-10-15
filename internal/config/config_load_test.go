package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goProxy/internal/cache"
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
