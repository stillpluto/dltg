package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateListen(t *testing.T) {
	valid := []string{
		"127.0.0.1:18787",
		"[::1]:18787",
		"localhost:8080",
		"unix:///tmp/dltg-test.sock",
	}
	for _, addr := range valid {
		if err := ValidateListen(addr); err != nil {
			t.Errorf("ValidateListen(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		"0.0.0.0:18787",
		"192.168.1.10:18787",
		"127.0.0.1:0",
		"127.0.0.1:99999",
		"127.0.0.1",
		"unix://relative.sock",
		"unix://",
		"unix:///tmp/" + strings.Repeat("a", 100) + ".sock",
	}
	for _, addr := range invalid {
		if err := ValidateListen(addr); err == nil {
			t.Errorf("ValidateListen(%q) expected error, got nil", addr)
		}
	}
}

func TestValidateProxyURL(t *testing.T) {
	valid := []string{
		"",
		"socks5://127.0.0.1:7890",
		"socks5h://user:pass@127.0.0.1:1080",
		"http://127.0.0.1:7890",
		"http://user:pass@127.0.0.1:8080",
	}
	for _, p := range valid {
		if err := ValidateProxyURL(p); err != nil {
			t.Errorf("ValidateProxyURL(%q) unexpected error: %v", p, err)
		}
	}

	invalid := []string{
		"https://127.0.0.1:7890",
		"socks4://127.0.0.1:1080",
		"socks5://127.0.0.1",
		"://broken",
	}
	for _, p := range invalid {
		if err := ValidateProxyURL(p); err == nil {
			t.Errorf("ValidateProxyURL(%q) expected error, got nil", p)
		}
	}
}

func TestSaveAtomicLoadAndPermissions(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nested", "config.toml")

	token, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if len(token) != 64 {
		t.Fatalf("expected 64-char hex token, got %d", len(token))
	}

	cfg := &Config{
		Listen:    "127.0.0.1:18787",
		AuthToken: token,
		Telegram: TelegramConfig{
			APIID:       123456,
			APIHash:     "abcdef123456",
			ProxyURL:    "socks5://127.0.0.1:7890",
			SessionPath: filepath.Join(dir, "data", "session.json"),
		},
		Target: TargetConfig{
			UserID:           987654321,
			AccessHash:       1122334455,
			UsernameSnapshot: "alice",
			DisplayName:      "Alice",
		},
	}

	if err := SaveAtomic(cfgPath, cfg); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	if err := CheckFilePermissions(cfgPath); err != nil {
		t.Fatalf("CheckFilePermissions on 0600 file: %v", err)
	}

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := loaded.ValidateForServe(); err != nil {
		t.Fatalf("ValidateForServe: %v", err)
	}
	if loaded.MaxMediaBytes != DefaultMaxMediaBytes {
		t.Errorf("expected default MaxMediaBytes %d, got %d", DefaultMaxMediaBytes, loaded.MaxMediaBytes)
	}
	if loaded.RateLimit.IntervalSeconds != DefaultIntervalSeconds || loaded.RateLimit.Burst != DefaultBurst {
		t.Errorf("unexpected default rate_limit: %+v", loaded.RateLimit)
	}

	// 验证权限过宽检测
	if err := os.Chmod(cfgPath, 0o644); err != nil {
		t.Fatalf("Chmod 0644: %v", err)
	}
	if err := CheckFilePermissions(cfgPath); err == nil || !strings.Contains(err.Error(), "0644") {
		t.Fatalf("expected insecure permission error, got: %v", err)
	}
}

func TestValidateForServeRejectsMissingTargetOrShortToken(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	cfg.AuthToken = "short"
	cfg.Telegram.APIID = 100
	cfg.Telegram.APIHash = "hash"
	cfg.Target.UserID = 42

	if err := cfg.ValidateForServe(); err == nil {
		t.Fatal("expected error for short auth_token")
	}

	cfg.AuthToken = "0123456789abcdef"
	cfg.Target.UserID = 0
	if err := cfg.ValidateForServe(); err == nil {
		t.Fatal("expected error for missing target.user_id")
	}
}
