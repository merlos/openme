// Package health implements the authenticated, one-request health protocol.
package health

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	maxLine           = 512
	connectionTimeout = 5 * time.Second
)

// Status is a snapshot of a client's active firewall grant.
// Example: status.ExpiresAt.UTC().Format(time.RFC3339Nano).
// See https://openme.merlos.org/docs/protocol/health-check.html.
type Status struct {
	ExpiresAt time.Time
	Remaining time.Duration
}

// Certificate builds a self-signed TLS certificate from an Ed25519 seed or
// private key. The public key, not the certificate, is pinned. It returns an
// error for invalid keys or certificate generation failures.
// Example: cert, err := Certificate(privateKey).
// See https://openme.merlos.org/docs/protocol/health-check.html.
func Certificate(key []byte) (tls.Certificate, error) {
	if len(key) != ed25519.SeedSize && len(key) != ed25519.PrivateKeySize {
		return tls.Certificate{}, fmt.Errorf("invalid Ed25519 private key length")
	}
	private := ed25519.NewKeyFromSeed(key[:ed25519.SeedSize])
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(10, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, private.Public(), private)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("create health certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private}, nil
}

func peerKey(state tls.ConnectionState) (ed25519.PublicKey, error) {
	if len(state.PeerCertificates) != 1 {
		return nil, fmt.Errorf("expected one peer certificate")
	}
	cert := state.PeerCertificates[0]
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, fmt.Errorf("peer certificate outside validity period")
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid peer key")
	}
	return pub, nil
}

// Identify maps a registered client public key to its identity. It must reject
// revoked and expired keys. Example: name, ok := identify(publicKey).
// See https://openme.merlos.org/docs/protocol/health-check.html.
type Identify func(ed25519.PublicKey) (string, bool)

// Grant looks up an authenticated client's active grant for the connecting IP.
// Example: deadline, ok := grant("alice", net.ParseIP("192.0.2.1")).
// See https://openme.merlos.org/docs/protocol/health-check.html.
type Grant func(string, net.IP) (time.Time, bool)

// Serve accepts health connections until ctx is cancelled. Listener ownership
// belongs to Serve. It returns an error on unexpected accept failures.
// Example: err := Serve(ctx, listener, certificate, identify, grant).
// See https://openme.merlos.org/docs/protocol/health-check.html.
func Serve(ctx context.Context, listener net.Listener, cert tls.Certificate, identify Identify, grant Grant) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer listener.Close()
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			key, err := peerKey(state)
			if err != nil {
				return err
			}
			if _, ok := identify(key); !ok {
				return fmt.Errorf("unregistered client")
			}
			return nil
		},
	}
	go func() { <-ctx.Done(); listener.Close() }()
	semaphore := make(chan struct{}, 64)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("health accept: %w", err)
		}
		select {
		case semaphore <- struct{}{}:
			go func() { defer func() { <-semaphore }(); handle(conn, cfg, identify, grant) }()
		default:
			conn.Close()
		}
	}
}

func handle(raw net.Conn, cfg *tls.Config, identify Identify, grant Grant) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(connectionTimeout))
	conn := tls.Server(raw, cfg)
	if err := conn.Handshake(); err != nil {
		return
	}
	key, err := peerKey(conn.ConnectionState())
	if err != nil {
		return
	}
	name, ok := identify(key)
	if !ok {
		return
	}
	host, _, err := net.SplitHostPort(raw.RemoteAddr().String())
	if err != nil {
		return
	}
	ip := net.ParseIP(host)
	if initialExpiry, active := grant(name, ip); active && initialExpiry.Before(time.Now().Add(connectionTimeout)) {
		_ = raw.SetDeadline(initialExpiry)
	}
	line, err := readLine(conn)
	if err != nil || line != "OPENME" {
		_, _ = io.WriteString(conn, "KO\n")
		return
	}
	name, ok = identify(key)
	if !ok {
		return
	}
	expires, ok := grant(name, ip)
	remaining := time.Until(expires)
	if !ok || remaining <= 0 {
		_, _ = io.WriteString(conn, "KO\n")
		return
	}
	// Never keep the health connection open past the grant deadline.
	if deadline := time.Now().Add(connectionTimeout); expires.Before(deadline) {
		_ = raw.SetDeadline(expires)
	}
	_, _ = fmt.Fprintf(conn, "MIOPEN expires_at=%s remaining_ms=%d\n", expires.UTC().Format(time.RFC3339Nano), remaining.Milliseconds())
}

func readLine(r io.Reader) (string, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, maxLine+1), maxLine)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	if len(line) > maxLine || !strings.HasSuffix(line, "\n") {
		return "", fmt.Errorf("health line too long")
	}
	return strings.TrimSuffix(line, "\n"), nil
}

// Check authenticates both peers and queries the health service. serverKey must
// be the pinned 32-byte Ed25519 key; private is a 32-byte seed or 64-byte key.
// It returns the grant snapshot or an error; timeout bounds the entire exchange.
// Example: status, err := Check("example.com:54154", pin, private, time.Second).
// See https://openme.merlos.org/docs/protocol/health-check.html.
func Check(addr string, serverKey, private []byte, timeout time.Duration) (Status, error) {
	if timeout <= 0 {
		return Status{}, fmt.Errorf("health timeout must be positive")
	}
	if len(serverKey) != ed25519.PublicKeySize {
		return Status{}, fmt.Errorf("missing or invalid server health public key")
	}
	cert, err := Certificate(private)
	if err != nil {
		return Status{}, err
	}
	defer func() {
		key := cert.PrivateKey.(ed25519.PrivateKey)
		for i := range key {
			key[i] = 0
		}
	}()
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		// Default PKI verification is replaced by an explicit public-key pin.
		InsecureSkipVerify: true, //nolint:gosec
		VerifyConnection: func(state tls.ConnectionState) error {
			key, err := peerKey(state)
			if err != nil {
				return err
			}
			if !bytes.Equal(key, serverKey) {
				return fmt.Errorf("server health key mismatch")
			}
			return nil
		},
	}
	deadline := time.Now().Add(timeout)
	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return Status{}, err
	}
	defer raw.Close()
	_ = raw.SetDeadline(deadline)
	conn := tls.Client(raw, cfg)
	if err := conn.Handshake(); err != nil {
		return Status{}, fmt.Errorf("health TLS: %w", err)
	}
	if _, err := io.WriteString(conn, "OPENME\n"); err != nil {
		return Status{}, err
	}
	line, err := readLine(conn)
	if err != nil {
		return Status{}, err
	}
	return parseStatus(line)
}

func parseStatus(line string) (Status, error) {
	for i := 0; i < len(line); i++ {
		if line[i] != ' ' && (line[i] < 33 || line[i] > 126) {
			return Status{}, fmt.Errorf("invalid health response character")
		}
	}
	fields := strings.Split(line, " ")
	if len(fields) < 3 || fields[0] != "MIOPEN" {
		return Status{}, fmt.Errorf("health request rejected or malformed response")
	}
	values := make(map[string]string)
	for _, field := range fields[1:] {
		key, value, ok := strings.Cut(field, "=")
		if !ok || key == "" || value == "" {
			return Status{}, fmt.Errorf("invalid health field")
		}
		if _, duplicate := values[key]; duplicate {
			return Status{}, fmt.Errorf("duplicate health field")
		}
		values[key] = value
	}
	value := values["expires_at"]
	if !strings.HasSuffix(value, "Z") {
		return Status{}, fmt.Errorf("invalid expiry timezone")
	}
	expires, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return Status{}, fmt.Errorf("invalid expiry")
	}
	msText := values["remaining_ms"]
	if msText == "" || strings.Trim(msText, "0123456789") != "" {
		return Status{}, fmt.Errorf("invalid remaining duration")
	}
	ms, err := strconv.ParseInt(msText, 10, 64)
	if err != nil || ms > int64((time.Duration(1<<63-1))/time.Millisecond) {
		return Status{}, fmt.Errorf("invalid remaining duration")
	}
	return Status{ExpiresAt: expires, Remaining: time.Duration(ms) * time.Millisecond}, nil
}
