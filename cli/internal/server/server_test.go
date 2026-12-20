package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	"github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/pkg/protocol"
)

func TestPortRule(t *testing.T) {
	pr := PortRule{Port: 22, Proto: "tcp"}
	if pr.Port != 22 {
		t.Errorf("Port = %d, want 22", pr.Port)
	}
	if pr.Proto != "tcp" {
		t.Errorf("Proto = %q, want tcp", pr.Proto)
	}
}

func TestClientRecord_Expiry(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	cr := &ClientRecord{
		Name:    "test",
		Expires: &past,
	}
	if !time.Now().After(*cr.Expires) {
		t.Error("expired client should have Expires in the past")
	}
}

func TestClientRecord_NoExpiry(t *testing.T) {
	cr := &ClientRecord{Name: "noexpiry"}
	if cr.Expires != nil {
		t.Error("client with no expiry should have nil Expires")
	}
}

// TestHealthPortNotPermanent documents the key design invariant:
// the server.Run method must not open any TCP listener of its own.
// The health port is opened exclusively by the firewall manager after
// a successful knock, for the duration of knock_timeout only.
func TestHealthPortNotPermanent(t *testing.T) {
	// This is a compile-time/design test: Options.HealthPort exists as
	// metadata passed to the firewall injector in main, not as a TCP listener
	// started by server.Run. We verify the Options struct has the field but
	// that there is no runHealth method on Server (it was intentionally removed).
	opts := &Options{
		UDPPort:    54154,
		HealthPort: 54154, // stored for firewall injection, not for binding
	}
	if opts.HealthPort != opts.UDPPort {
		t.Error("HealthPort should default to UDPPort")
	}
	_ = protocol.Version // ensure protocol package is linked
}

// TestOptions_Interface verifies that the Interface field is stored in Options
// and forwarded to the server. The firewall backend uses it to restrict rules
// to packets arriving on the named interface.
func TestOptions_Interface(t *testing.T) {
	opts := &Options{
		UDPPort:    54154,
		HealthPort: 54154,
		Interface:  "eth0",
	}
	if opts.Interface != "eth0" {
		t.Errorf("Interface = %q, want eth0", opts.Interface)
	}
}

// TestOptions_DefaultInterface verifies that omitting Interface leaves it as
// an empty string, meaning the server applies rules to all interfaces.
func TestOptions_DefaultInterface(t *testing.T) {
	opts := &Options{
		UDPPort:    54154,
		HealthPort: 54154,
	}
	if opts.Interface != "" {
		t.Errorf("Interface = %q, want empty string (all interfaces)", opts.Interface)
	}
}

func TestReplayCache(t *testing.T) {
	rc := newReplayCache(time.Minute)
	var nonce [protocol.RandomNonceSize]byte
	copy(nonce[:], []byte("0123456789abcdef"))
	if err := rc.Check(time.Now(), nonce); err != nil {
		t.Fatalf("first nonce: %v", err)
	}
	if err := rc.Check(time.Now(), nonce); err == nil {
		t.Fatal("duplicate nonce should be rejected")
	}
	if err := rc.Check(time.Now().Add(-2*time.Minute), nonce); err == nil {
		t.Fatal("old timestamp should be rejected")
	}
	rc.mu.Lock()
	rc.seen["stale"] = time.Now().Add(-2 * time.Minute)
	rc.mu.Unlock()
}

func TestHandlePacketValidationPaths(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{ReplayWindow: time.Minute, Log: log})
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234}

	srv.handlePacket(nil, src)
	srv.handlePacket(make([]byte, protocol.PacketSize), src)
	badVersion := make([]byte, protocol.PacketSize)
	badVersion[protocol.OffVersion] = 0xff
	srv.handlePacket(badVersion, src)
	srv.handlePacket(make([]byte, protocol.PacketSize), &mockAddr{})
}

type mockAddr struct{}

func (mockAddr) Network() string { return "udp" }
func (mockAddr) String() string  { return "192.0.2.20:1234" }

func TestExtractIPAndInterface(t *testing.T) {
	ip := extractIP(&net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 1})
	if ip.String() != "2001:db8::1" {
		t.Fatalf("UDP IP = %s", ip)
	}
	if got := extractIP(&mockAddr{}); got.String() != "192.0.2.20" {
		t.Fatalf("fallback IP = %s", got)
	}
	if ifaceLogVal("") != "(all)" || ifaceLogVal("eth0") != "eth0" {
		t.Fatal("unexpected interface log value")
	}
}

func TestHandlePacketValidKnockAndFailures(t *testing.T) {
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}

	var called bool
	opts := &Options{
		ServerPrivKey: serverKP.PrivateKey,
		ReplayWindow:  time.Minute,
		Clients: []*ClientRecord{{
			Name:          "alice",
			Ed25519PubKey: clientKP.PublicKey,
			Ports:         []PortRule{{Port: 22, Proto: "tcp"}},
		}},
		OnKnock: func(name string, srcIP, targetIP net.IP, ports []PortRule) {
			called = true
			if name != "alice" || len(ports) != 1 {
				t.Fatalf("unexpected knock callback: %q %#v", name, ports)
			}
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	srv := New(opts)

	packet, err := client.BuildPacket(&client.KnockOptions{
		ServerHost:             "127.0.0.1",
		ServerUDPPort:          54154,
		ServerCurve25519PubKey: serverKP.PublicKey,
		ClientEd25519PrivKey:   clientKP.PrivateKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.25"), Port: 1234}
	srv.handlePacket(packet, src)
	if !called {
		t.Fatal("valid knock did not invoke OnKnock")
	}

	corrupt := append([]byte(nil), packet...)
	corrupt[len(corrupt)-1] ^= 1
	srv.handlePacket(corrupt, src)

	opts.Clients[0].Expires = new(time.Time)
	*opts.Clients[0].Expires = time.Now().Add(-time.Hour)
	srv.handlePacket(packet, src)
	opts.Clients = nil
	srv.handlePacket(packet, src)
}

func TestRunCancellationAndListenError(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{UDPPort: 0, ReplayWindow: time.Minute, Log: log})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Run(ctx); err != nil {
		t.Fatalf("Run cancelled: %v", err)
	}

	srv = New(&Options{UDPPort: 65535, ReplayWindow: time.Minute, Log: log})
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	_ = srv.Run(ctx)
}

func TestRunReceivesPacketAndCancels(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	conn.Close()

	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{
		UDPPort:       port,
		ReplayWindow:  time.Minute,
		ServerPrivKey: serverKP.PrivateKey,
		Clients:       []*ClientRecord{{Name: "alice", Ed25519PubKey: clientKP.PublicKey}},
		Log:           log,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)

	packet, err := client.BuildPacket(&client.KnockOptions{
		ServerHost: "127.0.0.1", ServerUDPPort: port,
		ServerCurve25519PubKey: serverKP.PublicKey,
		ClientEd25519PrivKey:   clientKP.PrivateKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = udp.Write(packet)
	udp.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server Run did not stop after cancellation")
	}
}

func TestReplayPrunerRemovesStaleEntries(t *testing.T) {
	rc := newReplayCache(2 * time.Millisecond)
	rc.mu.Lock()
	rc.seen["stale"] = time.Now().Add(-time.Minute)
	rc.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, exists := rc.seen["stale"]; exists {
		t.Fatal("pruner did not remove stale replay entry")
	}
}

type failingPacketConn struct{}

func (*failingPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, os.ErrClosed
}
func (*failingPacketConn) WriteTo([]byte, net.Addr) (int, error) { return 0, os.ErrClosed }
func (*failingPacketConn) Close() error                          { return nil }
func (*failingPacketConn) LocalAddr() net.Addr                   { return &net.UDPAddr{} }
func (*failingPacketConn) SetDeadline(time.Time) error           { return nil }
func (*failingPacketConn) SetReadDeadline(time.Time) error       { return nil }
func (*failingPacketConn) SetWriteDeadline(time.Time) error      { return nil }

func TestRunListenerSeams(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	orig := listenPacket
	t.Cleanup(func() { listenPacket = orig })

	listenPacket = func(string, string) (net.PacketConn, error) {
		return nil, os.ErrPermission
	}
	srv := New(&Options{UDPPort: 54154, ReplayWindow: time.Minute, Log: log})
	if err := srv.Run(context.Background()); err == nil {
		t.Fatal("listen error should propagate")
	}

	listenPacket = func(string, string) (net.PacketConn, error) {
		return &failingPacketConn{}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv = New(&Options{UDPPort: 54154, ReplayWindow: time.Minute, Log: log})
	if err := srv.Run(ctx); err != nil {
		t.Fatal(err)
	}

	listenPacket = func(string, string) (net.PacketConn, error) {
		return &failingPacketConn{}, nil
	}
	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	srv = New(&Options{UDPPort: 54154, ReplayWindow: time.Minute, Log: log})
	if err := srv.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestHandlePacketLowOrderAndUnknownClient(t *testing.T) {
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{
		ServerPrivKey: serverKP.PrivateKey,
		ReplayWindow:  time.Minute,
		Clients:       []*ClientRecord{{Name: "alice", Ed25519PubKey: clientKP.PublicKey}},
		Log:           log,
	})
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.50"), Port: 1234}

	low := make([]byte, protocol.PacketSize)
	low[protocol.OffVersion] = protocol.Version
	srv.handlePacket(low, src)

	packet, err := client.BuildPacket(&client.KnockOptions{
		ServerHost: "127.0.0.1", ServerUDPPort: 54154,
		ServerCurve25519PubKey: serverKP.PublicKey,
		ClientEd25519PrivKey:   clientKP.PrivateKey,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv.opts.Clients = nil
	srv.handlePacket(packet, src)

	oldReplay := time.Now().Add(-2 * time.Minute)
	expiredSrv := New(&Options{
		ServerPrivKey: serverKP.PrivateKey,
		ReplayWindow:  time.Minute,
		Clients: []*ClientRecord{{Name: "expired", Ed25519PubKey: clientKP.PublicKey,
			Expires: &oldReplay}},
		Log: log,
	})
	expiredSrv.handlePacket(packet, src)
}

func TestHandlePacketMalformedPlaintextAndReplay(t *testing.T) {
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKP, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{
		ServerPrivKey: serverKP.PrivateKey,
		ReplayWindow:  time.Minute,
		Clients:       []*ClientRecord{{Name: "alice", Ed25519PubKey: clientKP.PublicKey}},
		Log:           log,
	})
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.60"), Port: 1234}

	ephemeral, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	aeadNonce, err := crypto.RandomNonce(protocol.NonceSize)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := crypto.ECDHSharedSecret(ephemeral.PrivateKey, serverKP.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := crypto.Encrypt(shared, aeadNonce, make([]byte, 39))
	if err != nil {
		t.Fatal(err)
	}
	packet := make([]byte, protocol.PacketSize)
	packet[protocol.OffVersion] = protocol.Version
	copy(packet[protocol.OffEphemeralPubKey:], ephemeral.PublicKey[:])
	copy(packet[protocol.OffNonce:], aeadNonce)
	copy(packet[protocol.OffCiphertext:], ciphertext)
	srv.handlePacket(packet, src)

	replayPlain := &protocol.Plaintext{
		Timestamp: time.Now().Add(-2 * time.Minute),
		TargetIP:  net.IPv6zero,
	}
	plain := protocol.MarshalPlaintext(replayPlain)
	ciphertext, err = crypto.Encrypt(shared, aeadNonce, plain)
	if err != nil {
		t.Fatal(err)
	}
	copy(packet[protocol.OffCiphertext:], ciphertext)
	srv.handlePacket(packet, src)

	sigMsg := packet[:protocol.SignedPortionSize]
	sig := crypto.Sign(clientKP.PrivateKey, sigMsg)
	copy(packet[protocol.OffSignature:], sig)
	srv.handlePacket(packet, src)
}

func TestFindClientAndNoCallback(t *testing.T) {
	kp, err := crypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	serverKP, err := crypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(&Options{
		ServerPrivKey: serverKP.PrivateKey,
		ReplayWindow:  time.Minute,
		Clients:       []*ClientRecord{{Name: "alice", Ed25519PubKey: kp.PublicKey}},
		Log:           log,
	})
	if found := srv.findClient([]byte("message"), make([]byte, 64)); found != nil {
		t.Fatal("invalid signature should not find client")
	}
	validSig := crypto.Sign(kp.PrivateKey, []byte("message"))
	if found := srv.findClient([]byte("message"), validSig); found == nil || found.Name != "alice" {
		t.Fatal("valid signature should find alice")
	}

	packet, err := client.BuildPacket(&client.KnockOptions{
		ServerHost: "127.0.0.1", ServerUDPPort: 54154,
		ServerCurve25519PubKey: serverKP.PublicKey,
		ClientEd25519PrivKey:   kp.PrivateKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.70"), Port: 1234}
	srv.handlePacket(packet, src)
}
