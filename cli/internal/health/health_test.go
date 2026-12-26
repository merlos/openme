package health

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func rsaCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private}
}

func startTestServer(t *testing.T, identify Identify, grant Grant) (string, ed25519.PublicKey) {
	t.Helper()
	pub, priv := keys(t)
	cert, err := Certificate(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, cert, identify, grant) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return ln.Addr().String(), pub
}

func TestAuthenticatedExchange(t *testing.T) {
	clientPub, clientPriv := keys(t)
	_, otherPriv := keys(t)
	deadline := time.Now().Add(20 * time.Second)
	identify := func(pub ed25519.PublicKey) (string, bool) { return "alice", clientPub.Equal(pub) }
	grant := func(name string, ip net.IP) (time.Time, bool) {
		return deadline, name == "alice" && ip.Equal(net.ParseIP("127.0.0.1"))
	}
	addr, pin := startTestServer(t, identify, grant)
	status, err := Check(addr, pin, clientPriv, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !status.ExpiresAt.Equal(deadline) || status.Remaining <= 0 || status.Remaining > 20*time.Second {
		t.Fatalf("unexpected status: %+v", status)
	}
	badPin, _ := keys(t)
	if _, err := Check(addr, badPin, clientPriv, time.Second); err == nil {
		t.Fatal("wrong server pin accepted")
	}
	if _, err := Check(addr, pin, otherPriv, time.Second); err == nil {
		t.Fatal("unregistered client accepted")
	}
	if _, err := Check(addr, nil, clientPriv, time.Second); err == nil {
		t.Fatal("missing pin accepted")
	}
	if _, err := Check(addr, pin, nil, time.Second); err == nil {
		t.Fatal("missing private key accepted")
	}
}

func TestNoGrantAndExpiredGrant(t *testing.T) {
	pub, priv := keys(t)
	for _, tc := range []struct {
		name   string
		expiry time.Time
		found  bool
	}{
		{"absent", time.Time{}, false}, {"expired", time.Now().Add(-time.Second), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, pin := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) },
				func(string, net.IP) (time.Time, bool) { return tc.expiry, tc.found })
			if _, err := Check(addr, pin, priv, time.Second); err == nil {
				t.Fatal("inactive grant accepted")
			}
		})
	}
}

func TestInvalidCommandAndConnectionClose(t *testing.T) {
	pub, priv := keys(t)
	addr, _ := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) },
		func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Minute), true })
	cert, err := Certificate(priv)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"OTHER\n", "OPENME\r\n", "OPENME extra\n", strings.Repeat("x", maxLine) + "\n", strings.Repeat("x", maxLine+1) + "\n"} {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{
			MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: []tls.Certificate{cert},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = fmt.Fprint(conn, request)
		line, err := readLine(conn)
		if err != nil || line != "KO" {
			t.Fatalf("request %q: line %q, err %v", request, line, err)
		}
		if _, err := readLine(conn); err == nil {
			t.Fatal("server left connection open")
		}
		conn.Close()
	}
}

func TestServeReportsUnexpectedListenerFailure(t *testing.T) {
	_, priv := keys(t)
	cert, err := Certificate(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	err = Serve(context.Background(), ln, cert, func(ed25519.PublicKey) (string, bool) { return "alice", true }, func(string, net.IP) (time.Time, bool) { return time.Time{}, false })
	if err == nil {
		t.Fatal("listener error was ignored")
	}
}

func TestShortLivedGrantCanBeQueried(t *testing.T) {
	pub, priv := keys(t)
	addr, pin := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) }, func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Second), true })
	if status, err := Check(addr, pin, priv, time.Second); err != nil || status.Remaining <= 0 {
		t.Fatalf("short-lived grant: %+v %v", status, err)
	}
}

func TestClientIdentityRecheckedBeforeResponse(t *testing.T) {
	pub, priv := keys(t)
	var checks atomic.Int64
	addr, pin := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) && checks.Add(1) < 3 },
		func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Minute), true })
	if _, err := Check(addr, pin, priv, time.Second); err == nil {
		t.Fatal("expired identity accepted after request")
	}
}

func TestClientRejectsNonEd25519Server(t *testing.T) {
	cert := rsaCertificate(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_ = conn.(*tls.Conn).Handshake()
			conn.Close()
		}
	}()
	pin, priv := keys(t)
	if _, err := Check(ln.Addr().String(), pin, priv, time.Second); err == nil {
		t.Fatal("non-Ed25519 server accepted")
	}
	<-done
}

func TestServerRejectsNonEd25519ClientCertificate(t *testing.T) {
	addr, _ := startTestServer(t, func(ed25519.PublicKey) (string, bool) { return "alice", true },
		func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Minute), true })
	cert := rsaCertificate(t)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}})
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = fmt.Fprint(conn, "OPENME\n")
	if line, err := readLine(conn); err == nil {
		t.Fatalf("non-Ed25519 client received %q", line)
	}
}

func TestClientIdentityRecheckedAfterHandshake(t *testing.T) {
	pub, priv := keys(t)
	var checks atomic.Int64
	addr, pin := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) && checks.Add(1) < 2 },
		func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Minute), true })
	if _, err := Check(addr, pin, priv, time.Second); err == nil {
		t.Fatal("expired identity accepted after handshake")
	}
}

func TestServerRequiresClientCertificate(t *testing.T) {
	addr, _ := startTestServer(t, func(ed25519.PublicKey) (string, bool) { return "alice", true },
		func(string, net.IP) (time.Time, bool) { return time.Now().Add(time.Minute), true })
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true})
	if err != nil {
		return
	} // A handshake rejection can be surfaced here or on the first read.
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = fmt.Fprint(conn, "OPENME\n")
	if line, err := readLine(conn); err == nil {
		t.Fatalf("unauthenticated client received %q", line)
	}
}

func TestConnectionCannotWaitPastGrantExpiry(t *testing.T) {
	pub, priv := keys(t)
	expires := time.Now().Add(2 * time.Second)
	addr, _ := startTestServer(t, func(key ed25519.PublicKey) (string, bool) { return "alice", pub.Equal(key) },
		func(string, net.IP) (time.Time, bool) { return expires, time.Now().Before(expires) })
	cert, err := Certificate(priv)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := readLine(conn); err == nil {
		t.Fatal("idle connection survived expiry")
	}
	if time.Now().After(expires.Add(time.Second)) {
		t.Fatal("connection closed too late")
	}
}

func TestPeerKeyValidation(t *testing.T) {
	pub, _ := keys(t)
	now := time.Now()
	cert := &x509.Certificate{PublicKey: pub, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	if got, err := peerKey(tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}); err != nil || !pub.Equal(got) {
		t.Fatalf("valid key: %v", err)
	}
	for _, c := range []*x509.Certificate{
		{PublicKey: pub, NotBefore: now.Add(time.Hour), NotAfter: now.Add(2 * time.Hour)},
		{PublicKey: pub, NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(-time.Hour)},
		{PublicKey: &rsa.PublicKey{}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)},
	} {
		if _, err := peerKey(tls.ConnectionState{PeerCertificates: []*x509.Certificate{c}}); err == nil {
			t.Fatal("invalid peer accepted")
		}
	}
	if _, err := peerKey(tls.ConnectionState{}); err == nil {
		t.Fatal("missing certificate accepted")
	}
	if _, err := peerKey(tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert, cert}}); err == nil {
		t.Fatal("certificate chain accepted")
	}
}

func TestCheckRejectsUnavailableEndpoint(t *testing.T) {
	pub, priv := keys(t)
	if _, err := Check("127.0.0.1:1", pub, priv, time.Second); err == nil {
		t.Fatal("unavailable endpoint accepted")
	}
	if _, err := Check("127.0.0.1:1", pub, priv, 0); err == nil {
		t.Fatal("invalid timeout accepted")
	}
}

func TestParseStatus(t *testing.T) {
	valid := "MIOPEN remaining_ms=1000 extra=value expires_at=2026-12-23T12:34:56Z"
	got, err := parseStatus(valid)
	if err != nil || got.Remaining != time.Second {
		t.Fatalf("valid: %+v %v", got, err)
	}
	invalid := []string{
		"KO", "MIOPEN expires_at=2026-12-23T12:34:56Z", "MIOPEN expires_at=2026-12-23T12:34:56+01:00 remaining_ms=1",
		"MIOPEN expires_at=badZ remaining_ms=1", "MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=-1",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=9999999999999999999999",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=1 remaining_ms=2",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=1 empty=",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=1 extra=value\r",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=1 extra=bad\tvalue",
		"MIOPEN expires_at=2026-12-23T12:34:56Z remaining_ms=1 extra=ñ",
	}
	for _, s := range invalid {
		if _, err := parseStatus(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
