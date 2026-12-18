package mcp

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("OPENAUDIO_MCP_ENABLED", "true")
	t.Setenv("OPENAUDIO_MCP_API_KEY", "0xabc")
	t.Setenv("OPENAUDIO_ENV", "prod")

	cfg := ConfigFromEnv(mustURL(t, "https://node.example/some/path?q=1"))
	if !cfg.Enabled {
		t.Error("expected enabled")
	}
	if cfg.PublicURL != "https://node.example/mcp" {
		t.Errorf("PublicURL = %q", cfg.PublicURL)
	}
	if cfg.Environment != "production" {
		t.Errorf("Environment = %q", cfg.Environment)
	}
	if cfg.Port != defaultPort || cfg.TargetURL() != "http://127.0.0.1:3333" {
		t.Errorf("Port = %d, TargetURL = %q", cfg.Port, cfg.TargetURL())
	}
}

func TestDisabledByDefault(t *testing.T) {
	cfg := ConfigFromEnv(mustURL(t, "https://node.example"))
	if cfg.Enabled {
		t.Fatal("MCP must be opt-in")
	}
	if err := Run(context.Background(), cfg, zap.NewNop()); err != nil {
		t.Fatalf("disabled Run returned %v", err)
	}
}

func TestSdkEnvironment(t *testing.T) {
	for network, want := range map[string]string{
		"prod": "production", "mainnet": "production",
		"stage": "development", "dev": "development",
	} {
		if got := sdkEnvironment(network); got != want {
			t.Errorf("%s: got %s, want %s", network, got, want)
		}
	}
}

func TestValidate(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "node")
	entry := filepath.Join(dir, "audius-mcp.mjs")
	for _, f := range []string{node, entry} {
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ok := Config{Enabled: true, NodeBinary: node, Entry: entry, Port: 3333,
		PublicURL: "https://node.example/mcp", APIKey: "0xabc"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}

	cases := map[string]func(*Config){
		"no api key":   func(c *Config) { c.APIKey = "" },
		"http":         func(c *Config) { c.PublicURL = "http://node.example/mcp" },
		"bad port":     func(c *Config) { c.Port = 0 },
		"no node":      func(c *Config) { c.NodeBinary = filepath.Join(dir, "missing") },
		"no mcp build": func(c *Config) { c.Entry = filepath.Join(dir, "missing.mjs") },
	}
	for name, mutate := range cases {
		cfg := ok
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestEnvKeepsNodeSecretsOut(t *testing.T) {
	t.Setenv("OPENAUDIO_DELEGATE_PRIVATE_KEY", "secret")
	cfg := Config{APIKey: "0xabc", PublicURL: "https://node.example/mcp",
		Port: 3333, Environment: "production", MaxUploadMB: 50}
	joined := strings.Join(cfg.env(), "\n")
	if strings.Contains(joined, "secret") {
		t.Fatal("node secrets leaked into the sidecar environment")
	}
	for _, want := range []string{
		"PUBLIC_URL=https://node.example/mcp", "LISTEN_HOST=127.0.0.1",
		"AUDIUS_API_KEY=0xabc", "MAX_UPLOAD_MB=50",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestRunRestartsAndStops(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "runs")
	// A stand-in "node" that records each start and exits at once.
	script := filepath.Join(dir, "node")
	body := "#!/bin/sh\necho start >> " + marker + "\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "audius-mcp.mjs")
	if err := os.WriteFile(entry, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Enabled: true, NodeBinary: script, Entry: entry, Port: 3333,
		PublicURL: "https://node.example/mcp", APIKey: "0xabc"}

	ctx, cancel := context.WithTimeout(context.Background(), minBackoff+time.Second)
	defer cancel()
	if err := Run(ctx, cfg, zap.NewNop()); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	data, _ := os.ReadFile(marker)
	if runs := strings.Count(string(data), "start"); runs < 2 {
		t.Fatalf("expected a restart, saw %d run(s)", runs)
	}
}

func TestRoutes(t *testing.T) {
	want := []string{"/mcp", "/mcp/*",
		"/.well-known/oauth-authorization-server/mcp",
		"/.well-known/oauth-protected-resource/mcp"}
	got := Routes()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Routes() = %v", got)
	}
}
