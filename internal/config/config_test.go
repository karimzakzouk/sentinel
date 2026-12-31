package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
)

func TestDefaultAndLoadConfig(t *testing.T) {
	def := config.Default()
	if def.Policy.DefaultMode != "observe" || def.Storage.Driver != "sqlite" {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "sentinel.yaml")
	yamlBody := "storage:\n  driver: postgres\n  dsn: postgres://u:p@rds:5432/sentinel\npolicy:\n  default_mode: approve\n"
	if err := os.WriteFile(p, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Storage.Driver != "postgres" || cfg.Policy.DefaultMode != "approve" {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
}
