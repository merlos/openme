package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/config"
	"github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/firewall"
	"github.com/spf13/cobra"
)

func TestLoggerAndHelpHint(t *testing.T) {
	for _, level := range []string{"debug", "warn", "error", "info", "unexpected"} {
		logLevel = level
		if newLogger() == nil {
			t.Fatalf("newLogger returned nil for %q", level)
		}
	}
	hinted := withHelpHint(func(*cobra.Command, []string) error { return os.ErrNotExist })
	if hinted(&cobra.Command{Use: "test"}, nil) == nil {
		t.Fatal("withHelpHint should preserve errors")
	}
	if err := withHelpHint(func(*cobra.Command, []string) error { return nil })(&cobra.Command{Use: "test"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestFormattingAndInactiveSessions(t *testing.T) {
	now := time.Now()
	st := firewall.ServerState{
		ActiveSessions: []firewall.SessionEntry{{ClientName: "alice"}},
		LastSeen:       map[string]time.Time{"alice": now, "bob": now.Add(-time.Hour)},
	}
	inactive := inactiveLastSeen(st)
	if len(inactive) != 1 || inactive["bob"].IsZero() {
		t.Fatalf("inactive last seen = %#v", inactive)
	}
	if formatDuration(30*time.Second) != "30s" || formatDuration(90*time.Second) != "1m30s" || formatDuration(2*time.Hour) != "2h" {
		t.Fatal("unexpected duration formatting")
	}
	ports := formatPorts([]firewall.SessionPortRule{{Port: 22, Proto: "tcp"}, {Port: 80, EndPort: 82, Proto: "tcp"}})
	if ports != "22/tcp, 80-82/tcp" {
		t.Fatalf("formatPorts = %q", ports)
	}
}

func TestBuildClientRecordsAndManagedPorts(t *testing.T) {
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.HealthPort = 8443
	cfg.Ports["default"] = []config.PortSpec{"22/tcp", "80-82/tcp"}
	cfg.Clients["alice"] = &config.ClientEntry{Ed25519PubKey: crypto.EncodeKey(clientKP.PublicKey), AllowedPorts: []config.PortSpec{"default"}}
	cfg.Clients["invalid"] = &config.ClientEntry{Ed25519PubKey: "not-base64"}

	if _, err := buildClientRecords(cfg); err == nil {
		t.Fatal("invalid client key should fail")
	}
	delete(cfg.Clients, "invalid")
	records, err := buildClientRecords(cfg)
	if err != nil || len(records) != 1 || len(records[0].Ports) == 0 {
		t.Fatalf("records=%#v err=%v", records, err)
	}

	cfg.Ports["bad"] = []config.PortSpec{"not-a-port"}
	if _, err := allManagedPorts(cfg); err == nil {
		t.Fatal("invalid named port group should fail")
	}
	delete(cfg.Ports, "bad")
	cfg.Clients["alice"].AllowedPorts = append(cfg.Clients["alice"].AllowedPorts, "443/tcp")
	ports, err := allManagedPorts(cfg)
	if err != nil || len(ports) == 0 {
		t.Fatalf("ports=%#v err=%v", ports, err)
	}
}

func TestCommandConstructors(t *testing.T) {
	for _, cmd := range []*cobra.Command{
		newSessionsCmd(), newServeCmd(), newKnockCmd(), newStatusCmd(),
		newListCmd(), newRevokeCmd(), newProfilesCmd(), newInitCmd(), newAddCmd(),
	} {
		if cmd.Name() == "" || cmd.Use == "" {
			t.Fatal("command is missing name or usage")
		}
	}
}

func TestListRevokeProfilesAndSessions(t *testing.T) {
	dir := t.TempDir()
	serverConfigPath = filepath.Join(dir, "server.yaml")
	clientConfigPath = filepath.Join(dir, "client.yaml")
	if err := runInit(false, "server.example.com", 54154, "nft", ""); err != nil {
		t.Fatal(err)
	}
	if err := runAdd("alice", false, "", "", "22/tcp", ""); err != nil {
		t.Fatal(err)
	}

	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientCfg := &config.ClientConfig{Profiles: map[string]*config.Profile{"default": {
		ServerHost: "server.example.com", ServerUDPPort: 54154,
		ServerPubKey: crypto.EncodeKey(serverKP.PublicKey[:]),
		PrivateKey:   crypto.EncodeKey(clientKP.PrivateKey), PublicKey: crypto.EncodeKey(clientKP.PublicKey),
		PostKnock: "echo done",
	}}}
	if err := config.SaveClientConfig(clientConfigPath, clientCfg); err != nil {
		t.Fatal(err)
	}
	if err := runList(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := runProfiles(""); err != nil {
		t.Fatal(err)
	}
	if err := runProfiles("default"); err != nil {
		t.Fatal(err)
	}

	state := filepath.Join(dir, "sessions.json")
	if err := printSessions(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte(`{"active_sessions":[{"client_name":"alice","ip":"192.0.2.1","ports":[{"port":22,"proto":"tcp"}],"opened_at":"2026-01-01T00:00:00Z","expires_at":"2026-01-01T00:01:00Z"}],"last_seen":{"alice":"2026-01-01T00:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := printSessions(state); err != nil {
		t.Fatal(err)
	}
	if err := runRevoke("alice"); err != nil {
		t.Fatal(err)
	}
	if err := runRevoke("missing"); err == nil {
		t.Fatal("revoke missing client should fail")
	}
}

func TestKnockStatusAndPostCheckPaths(t *testing.T) {
	dir := t.TempDir()
	clientConfigPath = filepath.Join(dir, "client.yaml")
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{"default": {
		ServerHost: "127.0.0.1", ServerUDPPort: 54154,
		ServerPubKey: crypto.EncodeKey(serverKP.PublicKey[:]),
		PrivateKey:   crypto.EncodeKey(clientKP.PrivateKey), PublicKey: crypto.EncodeKey(clientKP.PublicKey),
	}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := runKnock("", "0.0.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := runPostKnockCheck(""); err == nil {
		t.Fatal("closed health port should fail")
	}
	if err := runStatus("", false); err == nil {
		t.Fatal("closed health port should fail")
	}
	if err := runStatus("missing", false); err == nil {
		t.Fatal("missing profile should fail")
	}
}

func TestRunServeAndStatusErrors(t *testing.T) {
	serverConfigPath = filepath.Join(t.TempDir(), "missing.yaml")
	if err := runServe("", ""); err == nil {
		t.Fatal("missing server config should fail")
	}
	serverConfigPath = filepath.Join(t.TempDir(), "missing-client.yaml")
	clientConfigPath = filepath.Join(t.TempDir(), "missing-client.yaml")
	if err := runStatus("", false); err == nil {
		t.Fatal("missing client config should fail")
	}
}

func TestMainVersionAndSessionsWatch(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"openme", "--version"}
	main()
	os.Args = oldArgs

	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- runSessions(filepath.Join(dir, "missing.json"), true) }()
	time.Sleep(20 * time.Millisecond)
	process, _ := os.FindProcess(os.Getpid())
	_ = process.Signal(syscall.SIGINT)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("sessions watch did not stop")
	}
}

func TestRunKnockContinuousStopsOnInterrupt(t *testing.T) {
	dir := t.TempDir()
	clientConfigPath = filepath.Join(dir, "client.yaml")
	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{"default": {
		ServerHost: "127.0.0.1", ServerUDPPort: 1,
		ServerPubKey: crypto.EncodeKey(make([]byte, crypto.Curve25519KeySize)),
		PrivateKey:   crypto.EncodeKey(make([]byte, crypto.Ed25519PrivateKeySize)),
	}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- runKnockContinuous("", "0.0.0.0", 5*time.Millisecond, false)
	}()
	time.Sleep(20 * time.Millisecond)
	process, _ := os.FindProcess(os.Getpid())
	_ = process.Signal(syscall.SIGINT)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("continuous knock did not stop")
	}
}
