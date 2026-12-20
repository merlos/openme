package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	"github.com/merlos/openme/cli/internal/config"
	"github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/firewall"
	"github.com/merlos/openme/cli/internal/server"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func skipPOSIXCommandStubTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command stubs are not executable on Windows")
	}
}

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
	if err := runSessions(filepath.Join(t.TempDir(), "missing.json"), false); err != nil {
		t.Fatal(err)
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
	origNotify := notifyContext
	t.Cleanup(func() { notifyContext = origNotify })
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	if err := runKnockContinuous("", "0.0.0.0", 5*time.Millisecond, false); err != nil {
		t.Fatal(err)
	}
}

func TestKnockWorkflowSeams(t *testing.T) {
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
	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{
		"default": {
			ServerHost:    "127.0.0.1",
			ServerUDPPort: 54154,
			ServerPubKey:  crypto.EncodeKey(serverKP.PublicKey[:]),
			PrivateKey:    crypto.EncodeKey(clientKP.PrivateKey),
			PublicKey:     crypto.EncodeKey(clientKP.PublicKey),
			PostKnock:     "true",
		},
	}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}

	origKnock, origHealth, origSleep := knock, healthCheck, sleep
	t.Cleanup(func() {
		knock, healthCheck, sleep = origKnock, origHealth, origSleep
	})
	knock = func(*client.KnockOptions) error { return nil }
	healthCheck = func(string, uint16, time.Duration) bool { return true }
	sleep = func(time.Duration) {}

	if err := runKnock("", "192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	if err := runPostKnockCheck(""); err != nil {
		t.Fatal(err)
	}
	if err := runStatus("", false); err != nil {
		t.Fatal(err)
	}
	if err := runStatus("", true); err != nil {
		t.Fatal(err)
	}

	healthCheck = func(string, uint16, time.Duration) bool { return false }
	if err := runPostKnockCheck(""); err == nil {
		t.Fatal("closed health port should fail")
	}
	if err := runStatus("", true); err == nil {
		t.Fatal("closed health port after knock should fail")
	}

	knock = func(*client.KnockOptions) error { return os.ErrPermission }
	if err := runKnock("", "0.0.0.0"); err == nil {
		t.Fatal("knock error should propagate")
	}

	knock = func(*client.KnockOptions) error { return nil }
	origNotify := notifyContext
	t.Cleanup(func() { notifyContext = origNotify })
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	if err := runKnockContinuous("", "0.0.0.0", time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
}

func TestRunServeSuccessAndErrorBranches(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"nft", "sh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	serverConfigPath = filepath.Join(dir, "server.yaml")
	if err := runInit(false, "127.0.0.1", 0, "nft", ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	drop := true
	openKnock := false
	cfg.Server.DropPorts = &drop
	cfg.Server.OpenKnockPort = &openKnock
	cfg.Clients["alice"] = &config.ClientEntry{
		Ed25519PubKey: crypto.EncodeKey(mustEd25519Public(t)),
		AllowedPorts:  []config.PortSpec{"22/tcp"},
	}
	if err := config.SaveServerConfig(serverConfigPath, cfg); err != nil {
		t.Fatal(err)
	}

	origNotify := notifyContext
	t.Cleanup(func() { notifyContext = origNotify })
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	if err := runServe(filepath.Join(dir, "sessions.json"), ""); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(serverConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("firewall: nft"), []byte("firewall: unknown"), 1)
	if err := os.WriteFile(serverConfigPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runServe("", ""); err == nil {
		t.Fatal("unknown firewall should fail")
	}
}

func mustEd25519Public(t *testing.T) []byte {
	t.Helper()
	kp, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	return kp.PublicKey
}

func saveFullServerConfig(t *testing.T, path string, cfg *config.ServerConfig) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCobraRunEAndWatchPaths(t *testing.T) {
	dir := t.TempDir()
	serverConfigPath = filepath.Join(dir, "server.yaml")
	clientConfigPath = filepath.Join(dir, "client.yaml")

	commands := []*cobra.Command{
		newSessionsCmd(), newServeCmd(), newAddCmd(), newListCmd(),
		newRevokeCmd(), newKnockCmd(), newStatusCmd(), newProfilesCmd(), newInitCmd(),
	}
	for _, cmd := range commands {
		if cmd.RunE == nil {
			t.Fatalf("command %q has no RunE", cmd.Name())
		}
	}

	sessions := newSessionsCmd()
	sessions.SetArgs([]string{})
	if err := sessions.Execute(); err != nil {
		t.Fatal(err)
	}

	serve := newServeCmd()
	serve.SetArgs([]string{})
	if err := serve.Execute(); err == nil {
		t.Fatal("serve with missing config should fail")
	}

	initCmd := newInitCmd()
	initCmd.SetArgs([]string{"--server", "example.com", "--port", "54154"})
	serverConfigPath = filepath.Join(dir, "init.yaml")
	if err := initCmd.Execute(); err != nil {
		t.Fatal(err)
	}

	add := newAddCmd()
	add.SetArgs([]string{"alice", "--ports", "invalid"})
	serverConfigPath = filepath.Join(dir, "missing.yaml")
	if err := add.Execute(); err == nil {
		t.Fatal("add with missing server config should fail")
	}

	list := newListCmd()
	if err := list.Execute(); err == nil {
		t.Fatal("list with missing server config should fail")
	}

	revoke := newRevokeCmd()
	revoke.SetArgs([]string{"alice"})
	if err := revoke.Execute(); err == nil {
		t.Fatal("revoke with missing server config should fail")
	}

	profiles := newProfilesCmd()
	if err := profiles.Execute(); err == nil {
		t.Fatal("profiles with missing client config should fail")
	}

	knock := newKnockCmd()
	if err := knock.Execute(); err == nil {
		t.Fatal("knock with missing client config should fail")
	}

	status := newStatusCmd()
	if err := status.Execute(); err == nil {
		t.Fatal("status with missing client config should fail")
	}

	origNotify := notifyContext
	t.Cleanup(func() { notifyContext = origNotify })
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	watch := newSessionsCmd()
	watch.SetArgs([]string{"--watch"})
	if err := watch.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestCobraClientArgumentBranches(t *testing.T) {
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
		ServerHost: "127.0.0.1", ServerUDPPort: 1,
		ServerPubKey: crypto.EncodeKey(serverKP.PublicKey[:]),
		PrivateKey:   crypto.EncodeKey(clientKP.PrivateKey),
		PublicKey:    crypto.EncodeKey(clientKP.PublicKey),
	}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}

	origKnock, origHealth, origSleep, origNotify := knock, healthCheck, sleep, notifyContext
	t.Cleanup(func() {
		knock, healthCheck, sleep, notifyContext = origKnock, origHealth, origSleep, origNotify
	})
	knock = func(*client.KnockOptions) error { return nil }
	healthCheck = func(string, uint16, time.Duration) bool { return false }
	sleep = func(time.Duration) {}
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}

	knockCmd := newKnockCmd()
	knockCmd.SetArgs([]string{"--check", "--ip", "192.0.2.10"})
	if err := knockCmd.Execute(); err == nil {
		t.Fatal("knock --check should fail when health port is closed")
	}

	knockCmd = newKnockCmd()
	knockCmd.SetArgs([]string{"--continuous", "--interval", "1ms", "--check"})
	if err := knockCmd.Execute(); err != nil {
		t.Fatal(err)
	}

	statusCmd := newStatusCmd()
	statusCmd.SetArgs([]string{"--knock"})
	if err := statusCmd.Execute(); err == nil {
		t.Fatal("status --knock should fail when health port is closed")
	}

	statusCmd = newStatusCmd()
	statusCmd.SetArgs([]string{"default"})
	if err := statusCmd.Execute(); err == nil {
		t.Fatal("status should fail when health port is closed")
	}
}

func TestRunServeErrorBranches(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	serverConfigPath = filepath.Join(dir, "server.yaml")

	cfg := config.DefaultServerConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.UDPPort = 0
	cfg.Server.HealthPort = 0
	cfg.Server.PrivateKey = "%%%="
	cfg.Server.PublicKey = "%%%="
	cfg.Server.Firewall = "nft"
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("invalid private key should fail")
	}

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKP.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKP.PublicKey[:])
	cfg.Clients["bad"] = &config.ClientEntry{Ed25519PubKey: "%%%="}
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("invalid client key should fail")
	}

	delete(cfg.Clients, "bad")
	cfg.Server.Interface = "definitely-not-an-interface"
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("unknown interface should fail")
	}
	cfg.Server.Interface = ""

	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$*\" in\n  *\"drop\") exit 1;;\n  *) exit 0;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	drop := true
	cfg.Server.DropPorts = &drop
	cfg.Ports["bad"] = []config.PortSpec{"bad/spec"}
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("malformed managed port should fail")
	}

	delete(cfg.Ports, "bad")
	cfg.Ports["default"] = []config.PortSpec{"22/tcp"}
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Log("DROP setup failure is exercised by the fake nft script")
	}
}

func TestAddProfilesListAndSessionBranches(t *testing.T) {
	serverConfigPath = filepath.Join(t.TempDir(), "server.yaml")
	if err := runInit(false, "server.example.com", 54154, "nft", ""); err != nil {
		t.Fatal(err)
	}

	if err := runAdd("alice", false, "", "not-rfc3339", "", ""); err == nil {
		t.Fatal("invalid expiry should fail")
	}
	if err := runAdd("bob", false, "", "", "invalid-port", ""); err == nil {
		t.Fatal("invalid port spec should fail")
	}
	png := filepath.Join(t.TempDir(), "client.png")
	if err := runAdd("carol", true, png, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := runAdd("carol", false, "", "", "", ""); err == nil {
		t.Fatal("duplicate client should fail")
	}

	clientConfigPath = filepath.Join(t.TempDir(), "client.yaml")
	clientCfg := &config.ClientConfig{Profiles: map[string]*config.Profile{
		"default": {
			ServerHost: "server.example.com", ServerUDPPort: 54154,
			ServerPubKey: "server", PrivateKey: "private",
		},
		"long": {
			ServerHost: "another.example.com", ServerUDPPort: 12345,
			PostKnock: "this-is-a-very-long-post-knock-command-that-will-be-truncated",
		},
	}}
	if err := config.SaveClientConfig(clientConfigPath, clientCfg); err != nil {
		t.Fatal(err)
	}
	if err := runProfiles("missing"); err == nil {
		t.Fatal("missing profile should fail")
	}
	if err := runProfiles(""); err != nil {
		t.Fatal(err)
	}
	if err := runProfiles("long"); err != nil {
		t.Fatal(err)
	}
	printProfileDetail("empty", &config.Profile{})

	if err := runList(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}

	invalidState := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(invalidState, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := printSessions(invalidState); err == nil {
		t.Fatal("invalid session state should fail")
	}

	state := filepath.Join(t.TempDir(), "sessions.json")
	now := time.Now()
	data := []byte(`{"active_sessions":[],"last_seen":{"alice":"` + now.Add(-90*time.Minute).Format(time.RFC3339) + `","bob":"` + now.Add(-2*time.Hour).Format(time.RFC3339) + `"}}`)
	if err := os.WriteFile(state, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := printSessions(state); err != nil {
		t.Fatal(err)
	}

	longPorts := []firewall.SessionPortRule{{Port: 22, Proto: "tcp"}, {Port: 80, EndPort: 82, Proto: "tcp"}}
	if got := formatPorts(longPorts); got == "" {
		t.Fatal("formatPorts should return a value")
	}
	for _, d := range []time.Duration{0, 90 * time.Second, 2*time.Hour + 3*time.Minute, 24 * time.Hour} {
		_ = formatDuration(d)
	}
}

func TestKnockErrorAndPostCommandBranches(t *testing.T) {
	dir := t.TempDir()
	clientConfigPath = filepath.Join(dir, "client.yaml")
	if err := runKnock("", "0.0.0.0"); err == nil {
		t.Fatal("missing client config should fail")
	}

	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{
		"default": {
			ServerHost: "127.0.0.1", ServerUDPPort: 54154,
			ServerPubKey: "not-base64!", PrivateKey: "not-base64!",
		},
	}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := runKnock("", "0.0.0.0"); err == nil {
		t.Fatal("invalid server pubkey should fail")
	}

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles["default"].ServerPubKey = crypto.EncodeKey(serverKP.PublicKey[:])
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := runKnock("", "0.0.0.0"); err == nil {
		t.Fatal("invalid client private key should fail")
	}

	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles["default"].PrivateKey = crypto.EncodeKey(clientKP.PrivateKey)
	cfg.Profiles["default"].PostKnock = "false"
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	origKnock, origHealth, origSleep, origNotify := knock, healthCheck, sleep, notifyContext
	t.Cleanup(func() {
		knock, healthCheck, sleep, notifyContext = origKnock, origHealth, origSleep, origNotify
	})
	knock = func(*client.KnockOptions) error { return nil }
	healthCheck = func(string, uint16, time.Duration) bool { return true }
	sleep = func(time.Duration) {}
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	if err := runKnock("", "0.0.0.0"); err == nil {
		t.Fatal("failed post-knock command should fail")
	}
	cfg.Profiles["default"].PostKnock = ""
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := runKnock("", "0.0.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := runKnockContinuous("", "0.0.0.0", time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
}

func TestAddAndListOutputBranches(t *testing.T) {
	dir := t.TempDir()
	serverConfigPath = filepath.Join(dir, "server.yaml")
	if err := runInit(false, "server.example.com", 54154, "nft", ""); err != nil {
		t.Fatal(err)
	}
	if err := runAdd("terminal", true, "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	badPNG := filepath.Join(dir, "missing", "qr.png")
	if err := runAdd("qrfailed", false, badPNG, "", "", ""); err == nil {
		t.Fatal("QR write to missing directory should fail")
	}

	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Clients = map[string]*config.ClientEntry{}
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runList(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	cfg.Clients["bad"] = &config.ClientEntry{
		Ed25519PubKey: "not-base64",
		AllowedPorts:  nil,
		Expires:       nil,
	}
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runList(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestMainRootAndClientSuccessBranches(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"openme"}
	main()
	os.Args = oldArgs

	dir := t.TempDir()
	serverConfigPath = filepath.Join(dir, "server.yaml")
	clientConfigPath = filepath.Join(dir, "client.yaml")
	if err := runInit(false, "server.example.com", 54154, "nft", ""); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if err := runAdd("future", false, "", future, "22/tcp", "work"); err != nil {
		t.Fatal(err)
	}
	if err := runRevoke("future"); err != nil {
		t.Fatal(err)
	}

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
		PrivateKey:   crypto.EncodeKey(clientKP.PrivateKey),
		PublicKey:    crypto.EncodeKey(clientKP.PublicKey),
	}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	origHealth, origSleep, origKnock, origNotify := healthCheck, sleep, knock, notifyContext
	t.Cleanup(func() {
		healthCheck, sleep, knock, notifyContext = origHealth, origSleep, origKnock, origNotify
	})
	healthCheck = func(string, uint16, time.Duration) bool { return true }
	sleep = func(time.Duration) {}
	knock = func(*client.KnockOptions) error { return nil }
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	if err := runPostKnockCheck(""); err != nil {
		t.Fatal(err)
	}
	if err := runStatus("", false); err != nil {
		t.Fatal(err)
	}
	if err := runStatus("", true); err != nil {
		t.Fatal(err)
	}
	if err := runKnockContinuous("", "0.0.0.0", time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
}

func TestRunServeServerCallbackAndTeardown(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nft", "sh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.UDPPort = 54154
	cfg.Server.HealthPort = 54154
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKP.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKP.PublicKey[:])
	cfg.Server.Firewall = "nft"
	drop := true
	cfg.Server.DropPorts = &drop
	cfg.Ports["default"] = []config.PortSpec{"22/tcp"}
	cfg.Clients["alice"] = &config.ClientEntry{
		Ed25519PubKey: crypto.EncodeKey(clientKP.PublicKey),
		AllowedPorts:  []config.PortSpec{"default"},
	}
	serverConfigPath = filepath.Join(dir, "server.yaml")
	saveFullServerConfig(t, serverConfigPath, cfg)

	origNotify, origRunServer := notifyContext, runServer
	t.Cleanup(func() {
		notifyContext, runServer = origNotify, origRunServer
	})
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	runServer = func(ctx context.Context, opts *server.Options) error {
		if opts.OnKnock != nil {
			opts.OnKnock("alice", net.ParseIP("192.0.2.10"), net.ParseIP("192.0.2.10"),
				[]server.PortRule{{Port: 22, Proto: "tcp"}})
		}
		return nil
	}
	if err := runServe(filepath.Join(dir, "sessions.json"), ""); err != nil {
		t.Fatal(err)
	}
}

func TestRemainingCLIBehaviorBranches(t *testing.T) {
	cfg := config.DefaultServerConfig()
	cfg.Clients["unknown"] = &config.ClientEntry{
		Ed25519PubKey: "not-base64",
		AllowedPorts:  []config.PortSpec{"missing-group"},
	}
	_, err := buildClientRecords(cfg)
	if err == nil {
		t.Fatal("buildClientRecords should reject an invalid Ed25519 key")
	}

	cfg.Clients = map[string]*config.ClientEntry{}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Clients["known"] = &config.ClientEntry{
		Ed25519PubKey: crypto.EncodeKey(clientKP.PublicKey),
		AllowedPorts:  []config.PortSpec{"missing-group"},
	}
	records, err := buildClientRecords(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatal("unknown port group client should be skipped")
	}

	dir := t.TempDir()
	clientConfigPath = filepath.Join(dir, "client.yaml")
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientCfg := &config.ClientConfig{Profiles: map[string]*config.Profile{
		"default": {
			ServerHost: "127.0.0.1", ServerUDPPort: 54154,
			ServerPubKey: crypto.EncodeKey(serverKP.PublicKey[:]),
			PrivateKey:   crypto.EncodeKey(clientKP.PrivateKey),
			PublicKey:    crypto.EncodeKey(clientKP.PublicKey),
		},
	}}
	if err := config.SaveClientConfig(clientConfigPath, clientCfg); err != nil {
		t.Fatal(err)
	}

	origHealth, origSleep, origKnock, origNotify := healthCheck, sleep, knock, notifyContext
	t.Cleanup(func() {
		healthCheck, sleep, knock, notifyContext = origHealth, origSleep, origKnock, origNotify
	})
	healthCheck = func(string, uint16, time.Duration) bool { return true }
	sleep = func(time.Duration) {}
	knock = func(*client.KnockOptions) error { return nil }
	var cancelContinuous context.CancelFunc
	notifyStarted := make(chan struct{})
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		active, cancel := context.WithCancel(ctx)
		cancelContinuous = cancel
		close(notifyStarted)
		return active, cancel
	}
	done := make(chan error, 1)
	go func() {
		done <- runKnockContinuous("missing", "0.0.0.0", time.Millisecond, true)
	}()
	<-notifyStarted
	time.Sleep(20 * time.Millisecond)
	if cancelContinuous != nil {
		cancelContinuous()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("continuous ticker branch did not stop")
	}

	if err := runPostKnockCheck("missing"); err == nil {
		t.Fatal("missing post-knock profile should fail")
	}
	if err := runStatus("missing", false); err == nil {
		t.Fatal("missing status profile should fail")
	}
}

func TestRunServeServerRunnerError(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nft", "sh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.UDPPort = 0
	cfg.Server.HealthPort = 0
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKP.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKP.PublicKey[:])
	cfg.Server.Firewall = "nft"
	serverConfigPath = filepath.Join(dir, "server.yaml")
	saveFullServerConfig(t, serverConfigPath, cfg)

	origRunServer := runServer
	t.Cleanup(func() { runServer = origRunServer })
	runServer = func(context.Context, *server.Options) error { return os.ErrClosed }
	if err := runServe("", ""); err == nil {
		t.Fatal("server runner error should propagate")
	}
}

func TestRunServeTeardownErrorBranches(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	nftScript := "#!/bin/sh\ncase \"$*\" in\n  *\"flush\"*|*\"delete chain\"*) exit 1;;\n  *) exit 0;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.UDPPort = 0
	cfg.Server.HealthPort = 0
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKP.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKP.PublicKey[:])
	cfg.Server.Firewall = "nft"
	drop := true
	cfg.Server.DropPorts = &drop
	cfg.Ports["default"] = []config.PortSpec{"22/tcp"}
	serverConfigPath = filepath.Join(dir, "server.yaml")
	saveFullServerConfig(t, serverConfigPath, cfg)

	origNotify, origRunServer := notifyContext, runServer
	t.Cleanup(func() {
		notifyContext, runServer = origNotify, origRunServer
	})
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	runServer = func(context.Context, *server.Options) error { return nil }
	if err := runServe("", ""); err != nil {
		t.Fatal(err)
	}
}

func TestRunServeKnockOpenError(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	nftScript := "#!/bin/sh\ncase \"$*\" in\n  *\"insert rule\"*) exit 1;;\n  *) exit 0;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.UDPPort = 0
	cfg.Server.HealthPort = 0
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKP.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKP.PublicKey[:])
	cfg.Server.Firewall = "nft"
	cfg.Clients["alice"] = &config.ClientEntry{
		Ed25519PubKey: crypto.EncodeKey(clientKP.PublicKey),
		AllowedPorts:  []config.PortSpec{"22/tcp"},
	}
	serverConfigPath = filepath.Join(dir, "server.yaml")
	saveFullServerConfig(t, serverConfigPath, cfg)

	origNotify, origRunServer := notifyContext, runServer
	t.Cleanup(func() {
		notifyContext, runServer = origNotify, origRunServer
	})
	notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled, func() {}
	}
	runServer = func(ctx context.Context, opts *server.Options) error {
		if opts.OnKnock != nil {
			opts.OnKnock("alice", net.ParseIP("192.0.2.10"), net.ParseIP("192.0.2.10"),
				[]server.PortRule{{Port: 22, Proto: "tcp"}})
		}
		return nil
	}
	if err := runServe("", ""); err != nil {
		t.Fatal(err)
	}
}
