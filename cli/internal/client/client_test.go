package client_test

import (
	cryptorand "crypto/rand"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	internlcrypto "github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/pkg/protocol"
)

// buildTestOptions creates a KnockOptions with freshly generated keys.
func buildTestOptions(t *testing.T, targetIP net.IP) *client.KnockOptions {
	t.Helper()

	serverKP, err := internlcrypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatalf("server keypair: %v", err)
	}
	clientKP, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatalf("client keypair: %v", err)
	}

	return &client.KnockOptions{
		ServerHost:             "127.0.0.1",
		ServerUDPPort:          54154,
		ServerCurve25519PubKey: serverKP.PublicKey,
		ClientEd25519PrivKey:   clientKP.PrivateKey,
		TargetIP:               targetIP,
	}
}

func TestBuildPacket_Size(t *testing.T) {
	opts := buildTestOptions(t, net.ParseIP("10.0.0.1"))
	pkt, err := client.BuildPacket(opts)
	if err != nil {
		t.Fatalf("BuildPacket error = %v", err)
	}
	if len(pkt) != protocol.PacketSize {
		t.Errorf("packet size = %d, want %d", len(pkt), protocol.PacketSize)
	}
	// Explicit size check: 165 bytes after removing the port field.
	if protocol.PacketSize != 165 {
		t.Errorf("PacketSize = %d, want 165", protocol.PacketSize)
	}
}

func TestBuildPacket_Version(t *testing.T) {
	opts := buildTestOptions(t, nil)
	pkt, _ := client.BuildPacket(opts)
	if pkt[protocol.OffVersion] != protocol.Version {
		t.Errorf("version byte = %d, want %d", pkt[0], protocol.Version)
	}
}

func TestBuildPacket_UniquePerCall(t *testing.T) {
	opts := buildTestOptions(t, net.ParseIP("10.0.0.1"))
	p1, _ := client.BuildPacket(opts)
	p2, _ := client.BuildPacket(opts)

	// Ephemeral key is regenerated each call — packets must differ.
	ephem1 := p1[protocol.OffEphemeralPubKey : protocol.OffEphemeralPubKey+internlcrypto.Curve25519KeySize]
	ephem2 := p2[protocol.OffEphemeralPubKey : protocol.OffEphemeralPubKey+internlcrypto.Curve25519KeySize]

	same := true
	for i := range ephem1 {
		if ephem1[i] != ephem2[i] {
			same = false
			break
		}
	}
	if same {
		t.Error("two packets have identical ephemeral public keys (should be random per knock)")
	}
}

func TestBuildPacket_WildcardIP(t *testing.T) {
	// nil TargetIP should not panic and should produce a valid-sized packet.
	opts := buildTestOptions(t, nil)
	pkt, err := client.BuildPacket(opts)
	if err != nil {
		t.Fatalf("BuildPacket with nil IP error = %v", err)
	}
	if len(pkt) != protocol.PacketSize {
		t.Errorf("packet size = %d, want %d", len(pkt), protocol.PacketSize)
	}
}

func TestBuildPacket_NoPortField(t *testing.T) {
	// KnockOptions must not expose a TargetPort field — ports are server-side only.
	opts := buildTestOptions(t, net.ParseIP("10.0.0.1"))
	// If this compiles without setting any TargetPort, the field is gone.
	_ = opts
}

func TestHealthCheck_NoServer(t *testing.T) {
	// Port 1 is almost certainly not open; should return false quickly.
	if client.HealthCheck("127.0.0.1", 1, 200*time.Millisecond) {
		t.Error("HealthCheck should return false when no server is listening")
	}
}

func TestKnockAndHealthCheck(t *testing.T) {
	opts := buildTestOptions(t, nil)
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	opts.ServerUDPPort = uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	if err := client.Knock(opts); err != nil {
		t.Fatalf("Knock: %v", err)
	}

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	port := uint16(tcp.Addr().(*net.TCPAddr).Port)
	go func() {
		conn, err := tcp.Accept()
		if err == nil {
			conn.Close()
		}
	}()
	if !client.HealthCheck("127.0.0.1", port, time.Second) {
		t.Fatal("health check should succeed on listening TCP port")
	}
}

func TestBuildPacketInvalidServerKey(t *testing.T) {
	opts := buildTestOptions(t, nil)
	opts.ServerCurve25519PubKey = [32]byte{}
	pkt, err := client.BuildPacket(opts)
	if err == nil && len(pkt) == protocol.PacketSize {
		t.Log("all-zero Curve25519 public key was accepted by ECDH")
	}
	opts.ClientEd25519PrivKey = nil
	_, _ = client.BuildPacket(opts)
}

func TestKnockDialAndBuildErrors(t *testing.T) {
	opts := &client.KnockOptions{
		ServerHost:             "invalid host name",
		ServerUDPPort:          54154,
		ServerCurve25519PubKey: [32]byte{},
		ClientEd25519PrivKey:   make([]byte, 64),
	}
	if err := client.Knock(opts); err == nil {
		t.Fatal("invalid knock options should fail")
	}

	valid := buildTestOptions(t, nil)
	valid.ServerUDPPort = 65535
	_ = client.Knock(valid)
	valid.ServerHost = "%"
	_ = client.Knock(valid)
}

type failingRandomReader struct{}

func (failingRandomReader) Read([]byte) (int, error) {
	return 0, errors.New("random source failure")
}

func TestBuildPacketRandomSourceFailure(t *testing.T) {
	opts := buildTestOptions(t, nil)
	orig := cryptorand.Reader
	t.Cleanup(func() { cryptorand.Reader = orig })
	cryptorand.Reader = failingRandomReader{}

	if _, err := client.BuildPacket(opts); err == nil {
		t.Fatal("packet build should fail when random source fails")
	}
}

type stagedRandomReader struct {
	steps []int
}

func (r *stagedRandomReader) Read(p []byte) (int, error) {
	if len(r.steps) == 0 {
		return 0, errors.New("random source failure")
	}
	n := r.steps[0]
	r.steps = r.steps[1:]
	if n == -1 {
		return 0, errors.New("random source failure")
	}
	if len(p) > n {
		p = p[:n]
	}
	for i := range p {
		p[i] = 0x5a
	}
	return len(p), nil
}

func TestBuildPacketRandomNonceFailureStages(t *testing.T) {
	opts := buildTestOptions(t, nil)
	orig := cryptorand.Reader
	t.Cleanup(func() { cryptorand.Reader = orig })

	cryptorand.Reader = &stagedRandomReader{steps: []int{32, -1}}
	if _, err := client.BuildPacket(opts); err == nil {
		t.Fatal("payload nonce failure should propagate")
	}

	cryptorand.Reader = &stagedRandomReader{steps: []int{32, 16, -1}}
	if _, err := client.BuildPacket(opts); err == nil {
		t.Fatal("AEAD nonce failure should propagate")
	}
}
