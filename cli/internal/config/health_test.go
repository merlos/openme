package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddHealthIdentityRejectsInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	if err := AddHealthIdentity(filepath.Join(dir, "missing.yaml"), "priv", "pub"); err == nil {
		t.Fatal("missing file accepted")
	}
	for _, input := range []string{"[", "[]", "clients: {}\n", "server: []\n", "server:\n  health_public_key: existing\n"} {
		path := filepath.Join(dir, "invalid.yaml")
		if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := AddHealthIdentity(path, "priv", "pub"); err == nil {
			t.Fatalf("accepted config %q", input)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != input {
			t.Fatalf("rejected config changed: %q, %v", got, err)
		}
	}
}

func TestAddHealthIdentityPreservesExistingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	input := "# custom header\nserver:\n  host: example.com # server comment\n  private_key: existing\nclients:\n  alice:\n    ed25519_pubkey: original\n"
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddHealthIdentity(path, "private-health", "public-health"); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.HealthPrivateKey != "private-health" || cfg.Server.HealthPublicKey != "public-health" || cfg.Server.PrivateKey != "existing" || cfg.Clients["alice"].Ed25519PubKey != "original" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# custom header") || !strings.Contains(string(data), "# server comment") {
		t.Fatal("comments lost")
	}
	if err := AddHealthIdentity(path, "other-private", "other-public"); err == nil {
		t.Fatal("overwrote identity")
	}
	again, _ := os.ReadFile(path)
	if string(again) != string(data) {
		t.Fatal("failed update changed file")
	}
}
