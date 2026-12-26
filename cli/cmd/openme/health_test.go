package main

import (
	"context"
	"crypto/ed25519"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	"github.com/merlos/openme/cli/internal/config"
	"github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/health"
	"github.com/merlos/openme/cli/internal/server"
	"github.com/merlos/openme/cli/testdata/commandstub"
)

func TestInitRejectsInvalidConfigDirectory(t *testing.T) {
	oldPath := serverConfigPath
	t.Cleanup(func() { serverConfigPath = oldPath })
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	serverConfigPath = filepath.Join(parent, "config.yaml")
	if err := runInit(false, "127.0.0.1", 54154, "nft", ""); err == nil {
		t.Fatal("invalid parent accepted")
	}
}

func TestInitRejectsDirectoryConfigPath(t *testing.T) {
	oldPath := serverConfigPath
	t.Cleanup(func() { serverConfigPath = oldPath })
	serverConfigPath = t.TempDir()
	if err := runInit(true, "127.0.0.1", 54154, "nft", ""); err == nil {
		t.Fatal("directory accepted as config file")
	}
}

func TestHealthInitMigratesExistingConfig(t *testing.T) {
	oldPath := serverConfigPath
	t.Cleanup(func() { serverConfigPath = oldPath })
	serverConfigPath = filepath.Join(t.TempDir(), "server.yaml")
	cfg := config.DefaultServerConfig()
	cfg.Server.PrivateKey = "keep-existing-knock-key"
	if err := config.SaveServerConfig(serverConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	cmd := newHealthInitCmd()
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := crypto.DecodeKey(got.Server.HealthPrivateKey)
	if err != nil || len(priv) != ed25519.SeedSize {
		t.Fatal("invalid generated health seed")
	}
	pub, err := crypto.DecodeKey(got.Server.HealthPublicKey)
	if err != nil || !ed25519.NewKeyFromSeed(priv).Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(pub)) {
		t.Fatal("health key pair mismatch")
	}
	if got.Server.PrivateKey != cfg.Server.PrivateKey {
		t.Fatal("knock key changed")
	}
	if err := newHealthInitCmd().Execute(); err == nil {
		t.Fatal("second migration overwrote identity")
	}
}

func TestRunServeHealthIdentityValidation(t *testing.T) {
	commandstub.Setup(t)
	oldPath, oldRun := serverConfigPath, runServer
	t.Cleanup(func() { serverConfigPath, runServer = oldPath, oldRun })
	serverConfigPath = filepath.Join(t.TempDir(), "server.yaml")
	serverKey, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tlsKey, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.PrivateKey = crypto.EncodeKey(serverKey.PrivateKey[:])
	cfg.Server.PublicKey = crypto.EncodeKey(serverKey.PublicKey[:])
	cfg.Server.HealthPrivateKey = "not base64"
	cfg.Server.HealthPublicKey = crypto.EncodeKey(tlsKey.PublicKey)
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("invalid private key accepted")
	}
	cfg.Server.HealthPrivateKey = crypto.EncodeKey(tlsKey.PrivateKey.Seed())
	cfg.Server.HealthPublicKey = crypto.EncodeKey(make([]byte, 32))
	saveFullServerConfig(t, serverConfigPath, cfg)
	if err := runServe("", ""); err == nil {
		t.Fatal("mismatched public key accepted")
	}
	cfg.Server.HealthPublicKey = crypto.EncodeKey(tlsKey.PublicKey)
	saveFullServerConfig(t, serverConfigPath, cfg)
	runServer = func(_ context.Context, opts *server.Options) error {
		if opts.HealthCertificate == nil || opts.HealthGrant == nil {
			t.Fatal("health options missing")
		}
		ip := net.ParseIP("192.0.2.9")
		if _, ok := opts.HealthGrant("alice", ip); ok {
			t.Fatal("grant existed before knock")
		}
		opts.OnKnock("alice", ip, ip, []server.PortRule{{Port: cfg.Server.HealthPort, Proto: "tcp"}})
		if expiry, ok := opts.HealthGrant("alice", ip); !ok || !expiry.After(time.Now()) {
			t.Fatal("missing active grant")
		}
		if _, ok := opts.HealthGrant("bob", ip); ok {
			t.Fatal("wrong client received grant")
		}
		return nil
	}
	if err := runServe("", ""); err != nil {
		t.Fatal(err)
	}
}

func TestHealthListenerFailureCleansFirewall(t *testing.T) {
	logPath := commandstub.Setup(t)
	oldPath, oldRun := serverConfigPath, runServer
	t.Cleanup(func() { serverConfigPath, runServer = oldPath, oldRun })
	serverConfigPath = filepath.Join(t.TempDir(), "server.yaml")
	if err := runInit(false, "127.0.0.1", 54154, "nft", ""); err != nil {
		t.Fatal(err)
	}
	runServer = func(context.Context, *server.Options) error { return os.ErrExist }
	if err := runServe("", ""); err == nil {
		t.Fatal("listener error was lost")
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "delete chain inet filter openme") < 2 {
		t.Fatalf("firewall teardown missing after listener failure: %s", data)
	}
}

func TestHealthPortIsManaged(t *testing.T) {
	cfg := config.DefaultServerConfig()
	cfg.Server.HealthPort = 12345
	ports, err := allManagedPorts(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ports {
		if p.Port == 12345 && p.Proto == "tcp" {
			return
		}
	}
	t.Fatal("health port missing from managed firewall ports")
}

func TestCheckHealthUsesConfiguredPortAndPin(t *testing.T) {
	clientKey, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tlsKey, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := health.Certificate(tlsKey.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- health.Serve(ctx, ln, cert, func(key ed25519.PublicKey) (string, bool) { return "alice", clientKey.PublicKey.Equal(key) }, func(_ string, ip net.IP) (time.Time, bool) {
			return time.Now().Add(time.Minute), ip.Equal(net.ParseIP("127.0.0.1"))
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	profile := &config.Profile{ServerHost: "127.0.0.1", ServerUDPPort: 1, ServerHealthPort: uint16(ln.Addr().(*net.TCPAddr).Port), ServerHealthPubKey: crypto.EncodeKey(tlsKey.PublicKey), PrivateKey: crypto.EncodeKey(clientKey.PrivateKey)}
	if _, err := checkHealth(profile, time.Second); err != nil {
		t.Fatal(err)
	}
	profile.ServerUDPPort = profile.ServerHealthPort
	profile.ServerHealthPort = 0
	if _, err := checkHealth(profile, time.Second); err != nil {
		t.Fatalf("default health port: %v", err)
	}
	profile.ServerHealthPubKey = "invalid base64%"
	if _, err := checkHealth(profile, time.Second); err == nil {
		t.Fatal("invalid pin accepted")
	}
	profile.ServerHealthPubKey = crypto.EncodeKey(tlsKey.PublicKey)
	profile.PrivateKey = "invalid base64%"
	if _, err := checkHealth(profile, time.Second); err == nil {
		t.Fatal("invalid private key accepted")
	}
}

func TestNamedProfileKnockStillWorksWithoutHealthPin(t *testing.T) {
	oldPath, oldKnock := clientConfigPath, knock
	t.Cleanup(func() { clientConfigPath, knock = oldPath, oldKnock })
	clientConfigPath = filepath.Join(t.TempDir(), "client.yaml")
	serverKey, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{"work": {ServerHost: "work.example.com", ServerUDPPort: 54154, ServerPubKey: crypto.EncodeKey(serverKey.PublicKey[:]), PrivateKey: crypto.EncodeKey(clientKey.PrivateKey)}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	called := false
	knock = func(opts *client.KnockOptions) error {
		called = true
		if opts.ServerHost != "work.example.com" {
			t.Fatalf("wrong profile: %s", opts.ServerHost)
		}
		return nil
	}
	cmd := newKnockCmd()
	cmd.SetArgs([]string{"work"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("knock was not sent")
	}
}

func TestStatusRejectsMissingProfileAndFailedKnock(t *testing.T) {
	oldPath := clientConfigPath
	t.Cleanup(func() { clientConfigPath = oldPath })
	clientConfigPath = filepath.Join(t.TempDir(), "client.yaml")
	cfg := &config.ClientConfig{Profiles: map[string]*config.Profile{"default": {ServerHost: "127.0.0.1", ServerPubKey: "not base64%"}}}
	if err := config.SaveClientConfig(clientConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if err := runPostKnockCheck("missing"); err == nil {
		t.Fatal("missing profile accepted")
	}
	if err := runStatus("", true); err == nil {
		t.Fatal("failed knock reported successful")
	}
}

func TestRejectAmbiguousClientIdentities(t *testing.T) {
	kp, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Clients["one"] = &config.ClientEntry{Ed25519PubKey: crypto.EncodeKey(kp.PublicKey)}
	cfg.Clients["two"] = &config.ClientEntry{Ed25519PubKey: crypto.EncodeKey(kp.PublicKey)}
	if _, err := buildClientRecords(cfg); err == nil {
		t.Fatal("duplicate identities accepted")
	}
	delete(cfg.Clients, "two")
	cfg.Clients["one"].Ed25519PubKey = crypto.EncodeKey([]byte{1})
	if _, err := buildClientRecords(cfg); err == nil {
		t.Fatal("short public key accepted")
	}
}
