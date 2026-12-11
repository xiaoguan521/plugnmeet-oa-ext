package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadExampleConfig(t *testing.T) {
	cfgPath := filepath.Join("..", "..", "config.example.yaml")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to load config.example.yaml: %v", err)
	}
	if cfg.Server.Listen != ":8090" {
		t.Fatalf("unexpected listen: %s", cfg.Server.Listen)
	}
	if cfg.PlugNmeet.InternalURL != "http://plugnmeet-server:8080" {
		t.Fatalf("unexpected internal_url: %s", cfg.PlugNmeet.InternalURL)
	}
	if cfg.Redis.Addr != "redis:6379" {
		t.Fatalf("unexpected redis addr: %s", cfg.Redis.Addr)
	}
	if len(cfg.OA.AllowedHookHosts) == 0 {
		t.Fatal("expected allowed_hook_hosts configured")
	}
}

func TestLoadMissingRequiredFields(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(tmp, []byte("server:\n  listen: ':8090'\n"), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	if _, err := Load(tmp); err == nil {
		t.Fatal("expected validation error for missing required fields")
	}
}
