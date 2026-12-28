package server

import (
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	internlcrypto "github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/health"
)

func TestServerHealthListenerStartupFailures(t *testing.T) {
	kp, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := health.Certificate(kp.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := New(&Options{ReplayWindow: time.Minute, Log: log, HealthCertificate: &cert}).Run(context.Background()); err == nil {
		t.Fatal("missing grant lookup accepted")
	}
	// Match the server's wildcard listener so the port conflict is portable.
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	port := uint16(occupied.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = New(&Options{ReplayWindow: time.Minute, Log: log, HealthPort: port, HealthCertificate: &cert, HealthGrant: func(string, net.IP) (time.Time, bool) { return time.Time{}, false }}).Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "listening for health checks:") {
		t.Fatalf("expected occupied health port error, got %v", err)
	}
}

func TestServerKnockAndAuthenticatedHealth(t *testing.T) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpPort := uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	udp.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := tcp.Addr().String()
	tcpPort := uint16(tcp.Addr().(*net.TCPAddr).Port)
	tcp.Close()
	serverKey, err := internlcrypto.GenerateCurve25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tlsKey, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := health.Certificate(tlsKey.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var expiry time.Time
	knocked := make(chan struct{}, 1)
	srv := New(&Options{
		UDPPort: udpPort, HealthPort: tcpPort, HealthCertificate: &cert,
		ServerPrivKey: serverKey.PrivateKey, ReplayWindow: time.Minute,
		Clients: []*ClientRecord{{Name: "alice", Ed25519PubKey: clientKey.PublicKey}},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnKnock: func(_ string, _, _ net.IP, _ []PortRule) {
			mu.Lock()
			expiry = time.Now().Add(20 * time.Second)
			mu.Unlock()
			select {
			case knocked <- struct{}{}:
			default:
			}
		},
		HealthGrant: func(name string, ip net.IP) (time.Time, bool) {
			mu.Lock()
			defer mu.Unlock()
			return expiry, name == "alice" && ip.Equal(net.ParseIP("127.0.0.1")) && !expiry.IsZero()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	})
	knock := &client.KnockOptions{ServerHost: "127.0.0.1", ServerUDPPort: udpPort, ServerCurve25519PubKey: serverKey.PublicKey, ClientEd25519PrivKey: clientKey.PrivateKey}
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := client.Knock(knock); err != nil {
			t.Fatal(err)
		}
		select {
		case <-knocked:
			status, err := health.Check(tcpAddr, tlsKey.PublicKey, clientKey.PrivateKey, time.Second)
			if err != nil || status.Remaining <= 0 {
				t.Fatalf("health status = %+v, error %v", status, err)
			}
			return
		case <-ticker.C:
		case <-deadline:
			t.Fatal("knock not received")
		}
	}
}

func TestHealthIdentityRespectsExpiryAndDisable(t *testing.T) {
	clientKey, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	for _, record := range []*ClientRecord{
		{Name: "expired", Ed25519PubKey: clientKey.PublicKey, Expires: &past},
		{Name: "disabled", Ed25519PubKey: clientKey.PublicKey, DisableHealthPort: true},
	} {
		s := &Server{opts: &Options{Clients: []*ClientRecord{record}}}
		if _, ok := s.identifyHealthClient(ed25519.PublicKey(clientKey.PublicKey)); ok {
			t.Fatalf("accepted %s", record.Name)
		}
	}
}
