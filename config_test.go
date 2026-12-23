package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wrapper.toml")
	content := `[service]
name = "TestSvc"

[exec]
command = "cmd.exe"
args = ["/c", "echo ok"]
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig returned unexpected error: %v", err)
	}

	if cfg.Service.StartType != StartTypeAuto {
		t.Errorf("StartType = %q, want %q", cfg.Service.StartType, StartTypeAuto)
	}
	if cfg.Service.Interactive {
		t.Errorf("Interactive = true, want false")
	}
	if cfg.Log.Path != "wrapper.log" {
		t.Errorf("Log.Path = %q, want %q", cfg.Log.Path, "wrapper.log")
	}
	if cfg.Log.MaxBackup != 5 {
		t.Errorf("Log.MaxBackup = %d, want 5", cfg.Log.MaxBackup)
	}
	if cfg.Log.MaxSize != 5 {
		t.Errorf("Log.MaxSize = %d, want 5", cfg.Log.MaxSize)
	}
}

func TestLoadConfigNotFound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.toml")
	_, err := loadConfig(path)
	if err == nil {
		t.Fatal("expected error for missing config file")
	}
	if !strings.Contains(err.Error(), "config file not found") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestLoadConfigInvalidTOML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(path, []byte("[service\nname = bad"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := loadConfig(path)
	if err == nil {
		t.Fatal("expected error for invalid TOML")
	}
	if !strings.Contains(err.Error(), "parse config file failed") {
		t.Errorf("unexpected error: %v", err)
	}
}
