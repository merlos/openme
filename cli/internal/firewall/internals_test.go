package firewall

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/config"
)

func skipPOSIXCommandStubTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command stubs are not executable on Windows")
	}
}

type recordingBackend struct {
	openErr  error
	closeErr error
	opens    int
	closes   int
}

func (b *recordingBackend) Name() string                              { return "recording" }
func (b *recordingBackend) Setup(uint16, bool) error                  { return nil }
func (b *recordingBackend) Teardown(uint16) error                     { return nil }
func (b *recordingBackend) SetupDropRules([]config.PortRule) error    { return nil }
func (b *recordingBackend) TeardownDropRules([]config.PortRule) error { return nil }
func (b *recordingBackend) Open(net.IP, []config.PortRule) error {
	b.opens++
	return b.openErr
}
func (b *recordingBackend) Close(net.IP, []config.PortRule) error {
	b.closes++
	return b.closeErr
}

func TestManagerPersistenceRefreshAndSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "sessions.json")
	backend := &recordingBackend{}
	mgr := NewManager(backend, time.Hour, path, slog.Default())
	t.Cleanup(func() { mgr.CloseAll(context.Background()) })
	ports := []config.PortRule{{Port: 22, Proto: "tcp"}}

	if err := mgr.Open("alice", net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	st, err := ReadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ActiveSessions) != 1 || st.LastSeen["alice"].IsZero() {
		t.Fatalf("unexpected persisted state: %#v", st)
	}
	snapshot := mgr.Sessions()
	if len(snapshot.ActiveSessions) != 1 {
		t.Fatalf("active sessions = %d", len(snapshot.ActiveSessions))
	}

	if err := mgr.Open("alice", net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	if backend.opens != 1 {
		t.Fatalf("backend.Open called %d times, want 1", backend.opens)
	}

	// Trigger expiry after the persistence and refresh checks, without a short setup deadline.
	mgr.mu.Lock()
	mgr.sessions[ruleKey(net.ParseIP("192.0.2.1"), ports)].timer.Reset(0)
	mgr.mu.Unlock()

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for len(mgr.Sessions().ActiveSessions) != 0 {
		select {
		case <-deadline.C:
			t.Fatal("expired session remains active")
		case <-ticker.C:
		}
	}
}

func TestManagerBackendOpenError(t *testing.T) {
	backend := &recordingBackend{openErr: context.Canceled}
	mgr := NewManager(backend, time.Minute, "", slog.Default())
	err := mgr.Open("alice", net.ParseIP("192.0.2.2"), []config.PortRule{{Port: 443, Proto: "tcp"}})
	if err == nil {
		t.Fatal("Open should return backend error")
	}
	if len(mgr.Sessions().ActiveSessions) != 0 {
		t.Fatal("failed Open should not create a session")
	}
}

func TestStateReadWriteAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	state := ServerState{
		ActiveSessions: []SessionEntry{{ClientName: "bob", IP: "2001:db8::1"}},
		LastSeen:       map[string]time.Time{"bob": time.Now()},
	}
	if err := writeState(path, state); err != nil {
		t.Fatal(err)
	}
	got, err := ReadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveSessions[0].ClientName != "bob" {
		t.Fatalf("unexpected state: %#v", got)
	}
	if err := writeState("", state); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing state should return an error")
	}
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalid, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(invalid); err == nil {
		t.Fatal("invalid JSON should return an error")
	}

	parentFile := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeState(filepath.Join(parentFile, "state.json"), state); err == nil {
		t.Fatal("writeState with file parent should fail")
	}

	dirTarget := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeState(dirTarget, state); err == nil {
		t.Fatal("writeState rename over directory should fail")
	}
}

func TestFirewallHelpers(t *testing.T) {
	if got := ifaceArgs(""); got != nil {
		t.Fatalf("empty iface args = %v", got)
	}
	if got := ifaceArgs("eth0"); len(got) != 2 || got[1] != "eth0" {
		t.Fatalf("iface args = %v", got)
	}
	if got := nftIfaceArgs("eth0"); len(got) != 2 {
		t.Fatalf("nft iface args = %v", got)
	}
	if ifaceLogVal("") != "(all)" || ifaceLogVal("eth0") != "eth0" {
		t.Fatal("unexpected iface log value")
	}
	if portDport(config.PortRule{Port: 22}) != "22" {
		t.Fatal("unexpected port dport")
	}
	if portDport(config.PortRule{Port: 80, EndPort: 82}) != "80:82" {
		t.Fatal("unexpected port range dport")
	}
	if nftPortDport(config.PortRule{Port: 80, EndPort: 82}) != "80-82" {
		t.Fatal("unexpected nft range dport")
	}
	if ipTablesCmd(net.ParseIP("192.0.2.1")) != "iptables" {
		t.Fatal("IPv4 command should be iptables")
	}
	if ipTablesCmd(net.ParseIP("2001:db8::1")) != "ip6tables" {
		t.Fatal("IPv6 command should be ip6tables")
	}
	if nftFamily(net.ParseIP("192.0.2.1")) != "ip" || nftFamily(net.ParseIP("2001:db8::1")) != "ip6" {
		t.Fatal("unexpected nft family")
	}
}

func TestCommandHelpersWithMissingCommands(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := runCmd(log, "definitely-not-a-real-command", "arg"); err == nil {
		t.Fatal("missing command should fail")
	}
	if err := runNftScript(log, "invalid script"); err == nil {
		t.Fatal("missing nft should fail")
	}
}

func TestBackendMethodsBestEffortAndFailures(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ports := []config.PortRule{{Port: 22, Proto: "tcp"}, {Port: 80, Proto: "tcp", EndPort: 82}}

	ipt := &IPTablesBackend{Log: log, Interface: "eth0"}
	_ = ipt.Setup(54154, true)
	_ = ipt.Teardown(54154)
	_ = ipt.SetupDropRules(ports)
	_ = ipt.TeardownDropRules(ports)
	_ = ipt.Open(net.ParseIP("192.0.2.1"), ports)
	_ = ipt.Open(net.ParseIP("2001:db8::1"), ports)
	_ = ipt.Close(net.ParseIP("192.0.2.1"), ports)

	nft := &NFTablesBackend{Log: log, Interface: "eth0"}
	_ = nft.Setup(54154, true)
	_ = nft.Teardown(54154)
	_ = nft.SetupDropRules(ports)
	_ = nft.TeardownDropRules(ports)
	_ = nft.Open(net.ParseIP("192.0.2.1"), ports)
	_ = nft.Open(net.ParseIP("2001:db8::1"), ports)
	_ = nft.Close(net.ParseIP("192.0.2.1"), ports)

	if nft.Name() != "nft" || ipt.Name() != "iptables" {
		t.Fatal("unexpected backend name")
	}
}

func TestBackendMethodsWithFakeExecutables(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		path := filepath.Join(dir, name)
		content := "#!/bin/sh\nexit 0\n"
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ports := []config.PortRule{{Port: 22, Proto: "tcp"}, {Port: 80, Proto: "tcp", EndPort: 82}}

	ipt := &IPTablesBackend{Log: log, Interface: "eth0"}
	if err := ipt.Setup(54154, true); err != nil {
		t.Fatal(err)
	}
	if err := ipt.SetupDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Open(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Open(net.ParseIP("2001:db8::1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Close(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.TeardownDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Teardown(54154); err != nil {
		t.Fatal(err)
	}

	nft := &NFTablesBackend{Log: log, Interface: "eth0"}
	if err := nft.Setup(54154, true); err != nil {
		t.Fatal(err)
	}
	if err := nft.SetupDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Open(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Open(net.ParseIP("2001:db8::1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Close(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.TeardownDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Teardown(54154); err != nil {
		t.Fatal(err)
	}
}

func TestBackendCommandFailures(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	ipt := &IPTablesBackend{Log: log}
	if err := ipt.Setup(54154, true); err == nil {
		t.Fatal("iptables setup should fail")
	}
	if err := ipt.SetupDropRules([]config.PortRule{{Port: 22, Proto: "tcp"}}); err == nil {
		t.Fatal("iptables drop setup should fail")
	}
	if err := ipt.Open(net.ParseIP("192.0.2.1"), []config.PortRule{{Port: 22, Proto: "tcp"}}); err == nil {
		t.Fatal("iptables open should fail")
	}

	nft := &NFTablesBackend{Log: log}
	if err := nft.Setup(54154, true); err == nil {
		t.Fatal("nft setup should fail")
	}
	if err := nft.SetupDropRules([]config.PortRule{{Port: 22, Proto: "tcp"}}); err == nil {
		t.Fatal("nft drop setup should fail")
	}
	if err := nft.Open(net.ParseIP("192.0.2.1"), []config.PortRule{{Port: 22, Proto: "tcp"}}); err == nil {
		t.Fatal("nft open should fail")
	}
}

func TestBackendEmptyInterfaceFakeExecutables(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ports := []config.PortRule{{Port: 22, Proto: "tcp"}}

	ipt := &IPTablesBackend{Log: log}
	if err := ipt.Setup(54154, true); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Open(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
	nft := &NFTablesBackend{Log: log}
	if err := nft.Setup(54154, true); err != nil {
		t.Fatal(err)
	}
	if err := nft.Open(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}
}

func TestFirewallSuccessfulAndAlternateBranches(t *testing.T) {
	skipPOSIXCommandStubTest(t)

	dir := t.TempDir()
	for _, name := range []string{"iptables", "ip6tables", "nft", "sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ports := []config.PortRule{{Port: 22, Proto: "tcp"}}

	if err := runNftScript(log, "add table inet test\n"); err != nil {
		t.Fatal(err)
	}
	ipt := &IPTablesBackend{Log: log}
	if err := ipt.Setup(54154, false); err != nil {
		t.Fatal(err)
	}
	if err := ipt.SetupDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Close(net.ParseIP("192.0.2.1"), ports); err != nil {
		t.Fatal(err)
	}

	nft := &NFTablesBackend{Log: log}
	if err := nft.Setup(54154, false); err != nil {
		t.Fatal(err)
	}
	if err := nft.SetupDropRules(ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Open(net.ParseIP("2001:db8::1"), ports); err != nil {
		t.Fatal(err)
	}
	if err := nft.Close(net.ParseIP("2001:db8::1"), ports); err != nil {
		t.Fatal(err)
	}
}

func TestManagerPersistenceWriteFailure(t *testing.T) {
	parentFile := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parentFile, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(&recordingBackend{}, time.Minute,
		filepath.Join(parentFile, "sessions.json"), slog.Default())
	if err := mgr.Open("alice", net.ParseIP("192.0.2.1"),
		[]config.PortRule{{Port: 22, Proto: "tcp"}}); err != nil {
		t.Fatal(err)
	}
	mgr.CloseAll(context.Background())
}

type closeErrorBackend struct {
	recordingBackend
}

func (b *closeErrorBackend) Close(net.IP, []config.PortRule) error {
	return context.Canceled
}

func TestManagerAutoCloseError(t *testing.T) {
	mgr := NewManager(&closeErrorBackend{}, 5*time.Millisecond, "", slog.Default())
	if err := mgr.Open("alice", net.ParseIP("192.0.2.1"),
		[]config.PortRule{{Port: 22, Proto: "tcp"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if len(mgr.Sessions().ActiveSessions) != 0 {
		t.Fatal("close-error session should still be removed")
	}
}
