package firewall

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/config"
)

type healthBackend struct {
	mu        sync.Mutex
	closes    [][]config.PortRule
	opens     [][]config.PortRule
	fail      bool
	failClose bool
}

func (*healthBackend) Name() string                              { return "health-test" }
func (*healthBackend) Setup(uint16, bool) error                  { return nil }
func (*healthBackend) Teardown(uint16) error                     { return nil }
func (*healthBackend) SetupDropRules([]config.PortRule) error    { return nil }
func (*healthBackend) TeardownDropRules([]config.PortRule) error { return nil }
func (b *healthBackend) Open(_ net.IP, ports []config.PortRule) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.opens = append(b.opens, append([]config.PortRule(nil), ports...))
	if b.fail {
		return context.Canceled
	}
	return nil
}
func (b *healthBackend) Close(_ net.IP, ports []config.PortRule) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closes = append(b.closes, append([]config.PortRule(nil), ports...))
	if b.failClose {
		return context.Canceled
	}
	return nil
}

func TestHealthExpiryOwnershipAndRenewal(t *testing.T) {
	b := &healthBackend{}
	m := NewManager(b, 5*time.Minute, "", slog.Default())
	t.Cleanup(func() { m.CloseAll(context.Background()) })
	ip := net.ParseIP("192.0.2.1")
	ports := []config.PortRule{{Port: 54154, Proto: "tcp"}, {Port: 22, Proto: "tcp"}}
	if err := m.Open("alice", ip, ports); err != nil {
		t.Fatal(err)
	}
	alice, ok := m.HealthExpiry("alice", ip, 54154)
	if !ok {
		t.Fatal("missing alice grant")
	}
	if _, ok := m.HealthExpiry("bob", ip, 54154); ok {
		t.Fatal("shared IP granted wrong client")
	}
	if _, ok := m.HealthExpiry("alice", net.ParseIP("192.0.2.2"), 54154); ok {
		t.Fatal("wrong IP accepted")
	}
	if _, ok := m.HealthExpiry("alice", ip, 9999); ok {
		t.Fatal("wrong port accepted")
	}
	// Simulate alice's grant nearing expiry before bob knocks, without relying
	// on scheduler timing to separate the two clients' deadlines.
	m.mu.Lock()
	alice = time.Now().Add(time.Minute)
	m.sessions[ruleKey(ip, ports)].grants["alice"] = alice
	m.mu.Unlock()
	if err := m.Open("bob", ip, ports); err != nil {
		t.Fatal(err)
	}
	bob, ok := m.HealthExpiry("bob", ip, 54154)
	if !ok || !bob.After(alice) {
		t.Fatalf("bob expiry %v; alice %v", bob, alice)
	}
	if got, _ := m.HealthExpiry("alice", ip, 54154); !got.Equal(alice) {
		t.Fatal("another client's knock renewed alice")
	}
	m.mu.Lock()
	m.sessions[ruleKey(ip, ports)].grants["alice"] = time.Now().Add(-time.Second)
	m.mu.Unlock()
	if _, ok := m.HealthExpiry("alice", ip, 54154); ok {
		t.Fatal("expired alice grant accepted")
	}
	if _, ok := m.HealthExpiry("bob", ip, 54154); !ok {
		t.Fatal("renewed bob grant was closed early")
	}
}

func TestQueuedExpiryDoesNotCloseRenewedGrant(t *testing.T) {
	b := &healthBackend{}
	m := NewManager(b, time.Minute, "", slog.Default())
	t.Cleanup(func() { m.CloseAll(context.Background()) })
	ip := net.ParseIP("192.0.2.1")
	ports := []config.PortRule{{Port: 54154, Proto: "tcp"}}
	if err := m.Open("alice", ip, ports); err != nil {
		t.Fatal(err)
	}
	if err := m.Open("alice", ip, ports); err != nil {
		t.Fatal(err)
	}
	// Model the old timer callback running after the refresh completed.
	m.expireSession(ruleKey(ip, ports), "alice", ip, ports)
	if _, ok := m.HealthExpiry("alice", ip, 54154); !ok {
		t.Fatal("renewed grant was removed")
	}
	b.mu.Lock()
	closed := len(b.closes)
	b.mu.Unlock()
	if closed != 0 {
		t.Fatal("renewed firewall rule was closed")
	}
	m.CloseAll(context.Background())
	m.expireSession(ruleKey(ip, ports), "alice", ip, ports)
}

func TestHealthExpiryFailedOpen(t *testing.T) {
	b := &healthBackend{fail: true}
	m := NewManager(b, time.Minute, "", slog.Default())
	ip := net.ParseIP("192.0.2.1")
	if err := m.Open("alice", ip, []config.PortRule{{Port: 54154, Proto: "tcp"}}); err == nil {
		t.Fatal("expected failure")
	}
	if _, ok := m.HealthExpiry("alice", ip, 54154); ok {
		t.Fatal("failed rule treated as active")
	}
}

func TestFailedFirewallOpenAttemptsRollback(t *testing.T) {
	b := &healthBackend{fail: true, failClose: true}
	m := NewManager(b, time.Minute, "", slog.Default())
	ip := net.ParseIP("192.0.2.1")
	ports := []config.PortRule{{Port: 54154, Proto: "tcp"}, {Port: 22, Proto: "tcp"}}
	if err := m.Open("alice", ip, ports); err == nil {
		t.Fatal("failed backend accepted")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.closes) != 1 || len(b.closes[0]) != 2 {
		t.Fatalf("rollback did not cover attempted rules: %v", b.closes)
	}
	if _, ok := m.HealthExpiry("alice", ip, 54154); ok {
		t.Fatal("failed open created grant")
	}
}

func TestHealthGrantExpiresEvenWhenFirewallCloseFails(t *testing.T) {
	b := &healthBackend{failClose: true}
	m := NewManager(b, 50*time.Millisecond, "", slog.Default())
	t.Cleanup(func() { m.CloseAll(context.Background()) })
	ip := net.ParseIP("192.0.2.1")
	if err := m.Open("alice", ip, []config.PortRule{{Port: 54154, Proto: "tcp"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		closed := len(b.closes) > 0
		b.mu.Unlock()
		if closed {
			if _, ok := m.HealthExpiry("alice", ip, 54154); ok {
				t.Fatal("expired grant still reported active")
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("expiry callback not run")
}

func TestSharedPortSurvivesOtherRuleSetExpiry(t *testing.T) {
	b := &healthBackend{}
	m := NewManager(b, time.Hour, "", slog.Default())
	t.Cleanup(func() { m.CloseAll(context.Background()) })
	ip := net.ParseIP("192.0.2.3")
	first := []config.PortRule{{Port: 54154, Proto: "tcp"}, {Port: 54154, Proto: "tcp"}, {Port: 22, Proto: "tcp"}}
	second := []config.PortRule{{Port: 54154, Proto: "tcp"}, {Port: 443, Proto: "tcp"}}
	if err := m.Open("alice", ip, first); err != nil {
		t.Fatal(err)
	}
	if err := m.Open("bob", ip, second); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	if len(b.opens) != 2 || len(b.opens[0]) != 2 || len(b.opens[1]) != 1 || b.opens[1][0].Port != 443 {
		t.Fatalf("shared firewall rule was installed twice: %v", b.opens)
	}
	b.mu.Unlock()
	m.mu.Lock()
	sess := m.sessions[ruleKey(ip, first)]
	sess.entry.ExpiresAt = time.Now().Add(-time.Second)
	sess.timer.Stop()
	m.mu.Unlock()
	m.expireSession(ruleKey(ip, first), "alice", ip, first)
	b.mu.Lock()
	if len(b.closes) != 1 || len(b.closes[0]) != 1 || b.closes[0][0].Port != 22 {
		t.Fatalf("closed shared port: %v", b.closes)
	}
	b.mu.Unlock()
	if _, ok := m.HealthExpiry("bob", ip, 54154); !ok {
		t.Fatal("bob grant lost")
	}
	m.mu.Lock()
	sess = m.sessions[ruleKey(ip, second)]
	sess.entry.ExpiresAt = time.Now().Add(-time.Second)
	sess.timer.Stop()
	m.mu.Unlock()
	m.expireSession(ruleKey(ip, second), "bob", ip, second)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.closes) != 2 || len(b.closes[1]) != 2 || b.closes[1][0].Port != 54154 || b.closes[1][1].Port != 443 {
		t.Fatalf("last session did not close shared rule: %v", b.closes)
	}
}
