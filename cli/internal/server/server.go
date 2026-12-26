// Package server implements the openme SPA server.
//
// The server:
//  1. Listens on a UDP port for SPA knock packets.
//  2. Verifies each packet's Ed25519 signature against the client whitelist.
//  3. Decrypts the payload using ECDH with the ephemeral key in the packet.
//  4. Checks timestamp freshness and nonce uniqueness (replay protection).
//  5. Opens firewall rules (including the TCP health port) for the client's IP.
//
// The TLS health listener is subject to firewall filtering and separately checks
// client identity and the active grant. Its firewall rule is opened by a valid
// knock for knock_timeout; base filtering must also be configured.
package server

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	internlcrypto "github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/health"
	"github.com/merlos/openme/cli/pkg/protocol"
)

// KnockHandler is called by the server for each valid knock with the client
// name, the resolved source IP, the decrypted target IP (or source IP if
// wildcard), and the port rules to open.
type KnockHandler func(clientName string, srcIP, targetIP net.IP, ports []PortRule)

// PortRule mirrors config.PortRule to avoid a circular import.
type PortRule struct {
	Port    uint16
	Proto   string
	EndPort uint16 // non-zero when this represents a range [Port, EndPort]
}

// ClientRecord holds server-side data for a registered client.
type ClientRecord struct {
	// Name is the human-readable client identifier (e.g. "alice").
	Name string

	// Ed25519PubKey is the client's signing public key.
	Ed25519PubKey ed25519.PublicKey

	// Ports is the effective list of ports to open on a successful knock.
	// This already includes the health port unless DisableHealthPort is true.
	Ports []PortRule

	// Expires is an optional expiry time for this client's key.
	Expires *time.Time

	// DisableHealthPort prevents this client from using the health service.
	DisableHealthPort bool
}

// Options holds server startup configuration.
type Options struct {
	// UDPPort is the port to listen for SPA knock packets.
	UDPPort uint16

	// HealthPort is the TCP port used for post-knock liveness checks.
	// Its firewall rule is opened alongside the client's other ports after a
	// successful knock. Base firewall filtering must be configured separately.
	HealthPort uint16

	// HealthCertificate enables the TLS listener when non-nil.
	HealthCertificate *tls.Certificate
	// HealthGrant checks the active grant for an authenticated client and IP.
	HealthGrant health.Grant

	// ServerPrivKey is the server's Curve25519 private key (32 bytes).
	ServerPrivKey [internlcrypto.Curve25519KeySize]byte

	// ReplayWindow is the maximum accepted packet age.
	ReplayWindow time.Duration

	// Clients is the list of registered clients.
	Clients []*ClientRecord

	// OnKnock is called for each successfully verified knock.
	OnKnock KnockHandler

	// Interface is the optional network interface name the server is bound to.
	// When non-empty this is included in startup log messages.
	// Firewall rules are restricted to this interface by the Backend.
	// When empty all interfaces are used.
	Interface string

	// Log is the structured logger.
	Log *slog.Logger
}

// Server is the running openme server instance.
type Server struct {
	opts        *Options
	replayCache *replayCache
}

var listenPacket = net.ListenPacket

// New creates a new Server with the given options.
func New(opts *Options) *Server {
	return &Server{
		opts:        opts,
		replayCache: newReplayCache(opts.ReplayWindow),
	}
}

// Run starts the UDP listener and, when configured, the TLS health listener.
// It blocks until ctx is cancelled or a listener fails.
func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	addr := fmt.Sprintf(":%d", s.opts.UDPPort)
	conn, err := listenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("listening UDP %s: %w", addr, err)
	}
	defer conn.Close()

	var healthErr chan error
	if s.opts.HealthCertificate != nil {
		if s.opts.HealthGrant == nil {
			return fmt.Errorf("health grant lookup is not configured")
		}
		listener, err := net.Listen("tcp", fmt.Sprintf(":%d", s.opts.HealthPort))
		if err != nil {
			return fmt.Errorf("listening for health checks: %w", err)
		}
		healthCtx, cancelHealth := context.WithCancel(ctx)
		defer cancelHealth()
		healthErr = make(chan error, 1)
		go func() {
			err := health.Serve(healthCtx, listener, *s.opts.HealthCertificate, s.identifyHealthClient, s.opts.HealthGrant)
			healthErr <- err
			if err != nil {
				conn.Close()
			}
		}()
	}

	s.opts.Log.Info("openme server listening",
		"udp_port", s.opts.UDPPort,
		"health_port", s.opts.HealthPort,
		"interface", ifaceLogVal(s.opts.Interface),
		"note", "health access requires TLS authentication and an active grant",
	)

	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	buf := make([]byte, protocol.PacketSize*2) // oversized to detect bad packets
	for {
		n, srcAddr, err := conn.ReadFrom(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			case healthFailure := <-healthErr:
				return healthFailure
			default:
				s.opts.Log.Warn("UDP read error", "err", err)
				continue
			}
		}
		// The read buffer is reused on the next iteration; each handler owns its copy.
		packet := append([]byte(nil), buf[:n]...)
		go s.handlePacket(packet, srcAddr)
	}
}

// handlePacket processes a single received UDP packet.
// Every failure path silently discards the packet — the server never responds.
func (s *Server) handlePacket(raw []byte, srcAddr net.Addr) {
	srcIP := extractIP(srcAddr)

	if len(raw) != protocol.PacketSize {
		s.opts.Log.Debug("dropping packet: wrong size", "size", len(raw), "src", srcIP)
		return
	}
	if raw[protocol.OffVersion] != protocol.Version {
		s.opts.Log.Debug("dropping packet: wrong version", "version", raw[0], "src", srcIP)
		return
	}

	var ephemeralPub [internlcrypto.Curve25519KeySize]byte
	copy(ephemeralPub[:], raw[protocol.OffEphemeralPubKey:protocol.OffEphemeralPubKey+internlcrypto.Curve25519KeySize])

	sharedKey, err := internlcrypto.ECDHSharedSecret(s.opts.ServerPrivKey, ephemeralPub)
	if err != nil {
		s.opts.Log.Debug("ECDH failed", "src", srcIP, "err", err)
		return
	}

	nonce := raw[protocol.OffNonce : protocol.OffNonce+protocol.NonceSize]
	ciphertext := raw[protocol.OffCiphertext : protocol.OffCiphertext+protocol.CiphertextSize]

	plainBytes, err := internlcrypto.Decrypt(sharedKey, nonce, ciphertext)
	if err != nil {
		s.opts.Log.Debug("decryption failed", "src", srcIP)
		return
	}

	pt, err := protocol.UnmarshalPlaintext(plainBytes)
	if err != nil {
		s.opts.Log.Debug("unmarshal plaintext failed", "src", srcIP, "err", err)
		return
	}

	if err := s.replayCache.Check(pt.Timestamp, pt.RandomNonce); err != nil {
		s.opts.Log.Warn("replay detected", "src", srcIP, "err", err)
		return
	}

	sigMsg := raw[:protocol.SignedPortionSize]
	sig := raw[protocol.OffSignature : protocol.OffSignature+internlcrypto.Curve25519KeySize*2]

	client := s.findClient(sigMsg, sig)
	if client == nil {
		s.opts.Log.Warn("unknown or invalid client signature", "src", srcIP)
		return
	}

	if client.Expires != nil && time.Now().After(*client.Expires) {
		s.opts.Log.Warn("client key expired", "client", client.Name, "expired", *client.Expires)
		return
	}

	targetIP := pt.TargetIP
	if targetIP.IsUnspecified() {
		targetIP = srcIP
	}

	s.opts.Log.Info("valid knock received",
		"client", client.Name,
		"src", srcIP,
		"target_ip", targetIP,
		"fingerprint", internlcrypto.FingerprintKey(client.Ed25519PubKey),
	)

	if s.opts.OnKnock != nil {
		// client.Ports already includes the health port rule (injected by buildClientRecords).
		s.opts.OnKnock(client.Name, srcIP, targetIP, client.Ports)
	}
}

func (s *Server) identifyHealthClient(key ed25519.PublicKey) (string, bool) {
	for _, c := range s.opts.Clients {
		if !c.DisableHealthPort && c.Ed25519PubKey.Equal(key) && (c.Expires == nil || time.Now().Before(*c.Expires)) {
			return c.Name, true
		}
	}
	return "", false
}

// findClient iterates registered clients and returns the first whose Ed25519
// public key produces a valid signature over sigMsg. Returns nil if none match.
func (s *Server) findClient(sigMsg, sig []byte) *ClientRecord {
	for _, c := range s.opts.Clients {
		if internlcrypto.Verify(c.Ed25519PubKey, sigMsg, sig) {
			return c
		}
	}
	return nil
}

// ifaceLogVal returns iface or "(all)" for use in log messages.
func ifaceLogVal(iface string) string {
	if iface == "" {
		return "(all)"
	}
	return iface
}

// extractIP parses the IP address from a net.Addr (UDP remote address).
func extractIP(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.UDPAddr:
		return a.IP
	}
	host, _, _ := net.SplitHostPort(addr.String())
	return net.ParseIP(host)
}

// ────────────────────────────────────────────────────────────────────────────
// Replay cache
// ────────────────────────────────────────────────────────────────────────────

type replayCache struct {
	mu     sync.Mutex
	seen   map[string]time.Time
	window time.Duration
}

func newReplayCache(window time.Duration) *replayCache {
	rc := &replayCache{seen: make(map[string]time.Time), window: window}
	go rc.prune()
	return rc
}

// Check validates the timestamp is within the replay window and the nonce is
// fresh. Returns an error if either check fails; on success records the nonce.
func (rc *replayCache) Check(ts time.Time, nonce [protocol.RandomNonceSize]byte) error {
	if time.Since(ts).Abs() > rc.window {
		return protocol.ErrReplay
	}
	key := hex.EncodeToString(nonce[:])
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, seen := rc.seen[key]; seen {
		return protocol.ErrReplay
	}
	rc.seen[key] = time.Now()
	return nil
}

// prune removes expired nonces from the cache every window/2 interval.
func (rc *replayCache) prune() {
	ticker := time.NewTicker(rc.window / 2)
	defer ticker.Stop()
	for range ticker.C {
		rc.mu.Lock()
		cutoff := time.Now().Add(-rc.window)
		for k, t := range rc.seen {
			if t.Before(cutoff) {
				delete(rc.seen, k)
			}
		}
		rc.mu.Unlock()
	}
}
