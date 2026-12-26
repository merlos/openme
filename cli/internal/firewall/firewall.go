// Package firewall provides an abstraction over iptables and nftables for
// temporarily opening firewall rules on a successful SPA knock.
package firewall

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/merlos/openme/cli/internal/config"
)

// Backend is the interface implemented by both iptables and nftables backends.
type Backend interface {
	// Setup installs any infrastructure rules required by the backend.
	// Should be called once when the server starts, before the first Open.
	// When openKnockPort is true the backend also inserts a rule that accepts
	// UDP traffic on udpPort so knock packets can reach the server.
	// Set openKnockPort to false when the host firewall already opens that port.
	Setup(udpPort uint16, openKnockPort bool) error

	// Teardown removes the infrastructure rules installed by Setup.
	// Should be called once when the server stops, after CloseAll.
	Teardown(udpPort uint16) error

	// SetupDropRules installs DROP rules for each port in ports so that those
	// ports are blocked by default. Per-client ACCEPT rules inserted by Open
	// appear before the DROP rules in the chain, so authenticated clients are
	// still granted access. Should be called after Setup when drop_ports is true.
	SetupDropRules(ports []config.PortRule) error

	// TeardownDropRules removes the DROP rules previously installed by
	// SetupDropRules. Should be called before Teardown on server shutdown.
	TeardownDropRules(ports []config.PortRule) error

	// Open adds a firewall rule allowing traffic from srcIP to the given ports.
	Open(srcIP net.IP, ports []config.PortRule) error

	// Close removes the firewall rule for srcIP and ports.
	Close(srcIP net.IP, ports []config.PortRule) error

	// Name returns the backend name ("iptables" or "nft").
	Name() string
}

// activeSession bundles the auto-expiry timer with the session metadata so
// both can be managed under a single map entry.
type activeSession struct {
	entry SessionEntry
	timer *time.Timer
	// Each client has its own grant even when the underlying firewall rule is shared.
	grants map[string]time.Time
}

// Manager wraps a Backend and handles automatic rule expiry.
// It also maintains a session state file so `openme sessions` can display
// currently-open rules and per-client last-seen times without attaching to
// the running server process.
type Manager struct {
	backend   Backend
	timeout   time.Duration
	stateFile string // path to write ServerState JSON; empty = disabled
	mu        sync.Mutex
	sessions  map[string]*activeSession // keyed by ruleKey
	lastSeen  map[string]time.Time      // client name → most recent knock time
	log       *slog.Logger
}

// NewManager creates a Manager with the given backend, knock timeout, optional
// state-file path (empty string disables persistence), and logger.
//
// When stateFile is non-empty the manager writes a ServerState JSON snapshot
// after every Open/Close event, enabling `openme sessions` to read live state.
//
// See https://openme.merlos.org/docs/configuration/server.html
func NewManager(backend Backend, timeout time.Duration, stateFile string, log *slog.Logger) *Manager {
	return &Manager{
		backend:   backend,
		timeout:   timeout,
		stateFile: stateFile,
		sessions:  make(map[string]*activeSession),
		lastSeen:  make(map[string]time.Time),
		log:       log,
	}
}

// Open opens firewall rules for srcIP+ports and schedules automatic removal
// after the configured timeout.  If a rule already exists (e.g. a repeated
// knock), the timer is reset and the session start/expiry times are updated.
//
// clientName is recorded in the session state file so `openme sessions` can
// display human-readable names alongside IP addresses.
//
// See https://openme.merlos.org/docs/configuration/server.html
func (m *Manager) Open(clientName string, srcIP net.IP, ports []config.PortRule) error {
	key := ruleKey(srcIP, ports)
	// Build the session port list for state persistence.
	sessionPorts := make([]SessionPortRule, len(ports))
	for i, p := range ports {
		sessionPorts[i] = SessionPortRule{Port: p.Port, Proto: p.Proto, EndPort: p.EndPort}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// A refresh and expiry callback are serialized under the same lock.
	if sess, ok := m.sessions[key]; ok {
		now := time.Now()
		expiresAt := now.Add(m.timeout)
		m.lastSeen[clientName] = now
		sess.entry.ExpiresAt = expiresAt
		sess.entry.OpenedAt = now
		sess.grants[clientName] = expiresAt
		sess.timer.Reset(m.timeout)
		m.log.Info("firewall rule refreshed", "client", clientName, "ip", srcIP, "timeout", m.timeout)
		m.persistState()
		return nil
	}

	// Install each physical rule only once for this IP. Different sessions can
	// share it; duplicating iptables rules would leave a stale copy at expiry.
	var toOpen []config.PortRule
	seen := make(map[config.PortRule]bool)
	for _, p := range ports {
		if seen[p] {
			continue
		}
		seen[p] = true
		shared := false
		for _, other := range m.sessions {
			if other.entry.IP != srcIP.String() {
				continue
			}
			for _, op := range other.entry.Ports {
				if p.Port == op.Port && p.EndPort == op.EndPort && p.Proto == op.Proto {
					shared = true
					break
				}
			}
			if shared {
				break
			}
		}
		if !shared {
			toOpen = append(toOpen, p)
		}
	}
	if len(toOpen) > 0 {
		if err := m.backend.Open(srcIP, toOpen); err != nil {
			// A backend can fail after installing some rules. These rules were not
			// shared by existing sessions, so a best-effort rollback is safe.
			if rollbackErr := m.backend.Close(srcIP, toOpen); rollbackErr != nil {
				m.log.Error("rolling back firewall rules", "ip", srcIP, "err", rollbackErr)
			}
			return fmt.Errorf("opening firewall rules: %w", err)
		}
	}
	now := time.Now()
	expiresAt := now.Add(m.timeout)
	m.lastSeen[clientName] = now
	entry := SessionEntry{
		ClientName: clientName,
		IP:         srcIP.String(), Ports: sessionPorts, OpenedAt: now, ExpiresAt: expiresAt,
	}
	sess := &activeSession{entry: entry, grants: map[string]time.Time{clientName: expiresAt}}
	m.sessions[key] = sess
	sess.timer = time.AfterFunc(m.timeout, func() { m.expireSession(key, clientName, srcIP, ports) })
	m.persistState()

	m.log.Debug("firewall rule opened", "client", clientName, "ip", srcIP, "ports", ports, "timeout", m.timeout)
	return nil
}

// expireSession rechecks the deadline under the same lock as Open: a callback
// already queued when a knock refreshes the rule must not close that rule.
func (m *Manager) expireSession(key, clientName string, srcIP net.IP, ports []config.PortRule) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[key]
	if !ok {
		return
	}
	if remaining := time.Until(sess.entry.ExpiresAt); remaining > 0 {
		sess.timer.Reset(remaining)
		return
	}
	// Keep shared rules until the last session expires: nft deletes all matches.
	var closing []config.PortRule
	seen := make(map[config.PortRule]bool)
	for _, p := range ports {
		if seen[p] {
			continue
		}
		seen[p] = true
		shared := false
		for otherKey, other := range m.sessions {
			if otherKey == key || other.entry.IP != srcIP.String() {
				continue
			}
			for _, op := range other.entry.Ports {
				if p.Port == op.Port && p.EndPort == op.EndPort && p.Proto == op.Proto {
					shared = true
					break
				}
			}
			if shared {
				break
			}
		}
		if !shared {
			closing = append(closing, p)
		}
	}
	if err := m.backend.Close(srcIP, closing); err != nil {
		m.log.Error("auto-closing firewall rule", "ip", srcIP, "err", err)
	} else {
		m.log.Info("IP removed from firewall", "client", clientName, "ip", srcIP)
	}
	delete(m.sessions, key)
	m.persistState()
}

// HealthExpiry returns the authenticated client's active health grant for the
// connecting IP, or false if no matching, unexpired rule was installed.
// Example: expiry, ok := manager.HealthExpiry("alice", net.ParseIP("192.0.2.1"), 54154).
// See https://openme.merlos.org/docs/protocol/health-check.html.
func (m *Manager) HealthExpiry(clientName string, ip net.IP, port uint16) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var latest time.Time
	for _, sess := range m.sessions {
		if !ip.Equal(net.ParseIP(sess.entry.IP)) {
			continue
		}
		expiry, ok := sess.grants[clientName]
		if !ok || !expiry.After(time.Now()) {
			continue
		}
		for _, p := range sess.entry.Ports {
			if p.Proto == "tcp" && p.Port == port && p.EndPort == 0 && expiry.After(latest) {
				latest = expiry
			}
		}
	}
	return latest, !latest.IsZero()
}

// Sessions returns a point-in-time snapshot of the current manager state:
// all active sessions (rules still open) and the last-seen map.
//
// The returned ServerState is safe to read; it is a copy.
func (m *Manager) Sessions() ServerState {
	m.mu.Lock()
	defer m.mu.Unlock()

	active := make([]SessionEntry, 0, len(m.sessions))
	for _, s := range m.sessions {
		active = append(active, s.entry)
	}

	ls := make(map[string]time.Time, len(m.lastSeen))
	for k, v := range m.lastSeen {
		ls[k] = v
	}

	return ServerState{
		UpdatedAt:      time.Now(),
		ActiveSessions: active,
		LastSeen:       ls,
	}
}

// persistState writes the current state to the configured state file.
// Caller must hold m.mu.
func (m *Manager) persistState() {
	if m.stateFile == "" {
		return
	}
	active := make([]SessionEntry, 0, len(m.sessions))
	for _, s := range m.sessions {
		active = append(active, s.entry)
	}
	ls := make(map[string]time.Time, len(m.lastSeen))
	for k, v := range m.lastSeen {
		ls[k] = v
	}
	st := ServerState{
		ActiveSessions: active,
		LastSeen:       ls,
	}
	if err := writeState(m.stateFile, st); err != nil {
		m.log.Warn("failed to persist session state", "err", err, "path", m.stateFile)
	}
}

// CloseAll cancels all pending timers and removes all managed rules immediately.
// Should be called on server shutdown.
func (m *Manager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, sess := range m.sessions {
		sess.timer.Stop()
		delete(m.sessions, key)
		m.log.Info("firewall rule removed on shutdown", "client", sess.entry.ClientName, "ip", sess.entry.IP)
	}
	m.persistState()
}

// ruleKey produces a stable map key for an (IP, ports) combination.
func ruleKey(ip net.IP, ports []config.PortRule) string {
	key := ip.String()
	for _, p := range ports {
		key += fmt.Sprintf(":%s/%d-%d", p.Proto, p.Port, p.EndPort)
	}
	return key
}

// NewBackend creates a firewall backend by name ("iptables" or "nft").
// iface restricts all generated firewall rules to packets arriving on the named
// network interface (e.g. "eth0"). Pass an empty string to apply rules to all
// interfaces (the default behaviour).
//
// See https://openme.merlos.org/docs/configuration/server.html
func NewBackend(name string, log *slog.Logger, iface string) (Backend, error) {
	switch name {
	case "iptables":
		return &IPTablesBackend{Log: log, Interface: iface}, nil
	case "nft":
		return &NFTablesBackend{Log: log, Interface: iface}, nil
	default:
		return nil, fmt.Errorf("unknown firewall backend %q (use 'iptables' or 'nft')", name)
	}
}

// ifaceArgs returns []string{"-i", iface} when iface is non-empty, or nil.
// Used to add incoming-interface matching to iptables commands.
func ifaceArgs(iface string) []string {
	if iface == "" {
		return nil
	}
	return []string{"-i", iface}
}

// nftIfaceArgs returns []string{"iifname", iface} when iface is non-empty, or nil.
// Used to add incoming-interface matching to nft rules.
func nftIfaceArgs(iface string) []string {
	if iface == "" {
		return nil
	}
	return []string{"iifname", iface}
}

// ifaceLogVal returns iface or "(all)" for use in log messages.
func ifaceLogVal(iface string) string {
	if iface == "" {
		return "(all)"
	}
	return iface
}

// portDport returns the iptables --dport value for a PortRule:
// a single port number ("22") for single-port rules, or "lo:hi" for ranges.
func portDport(p config.PortRule) string {
	if p.EndPort == 0 || p.EndPort == p.Port {
		return fmt.Sprint(p.Port)
	}
	return fmt.Sprintf("%d:%d", p.Port, p.EndPort)
}

// nftPortDport returns the nft dport value for a PortRule:
// a single port number ("22") for single-port rules, or "lo-hi" for ranges.
func nftPortDport(p config.PortRule) string {
	if p.EndPort == 0 || p.EndPort == p.Port {
		return fmt.Sprint(p.Port)
	}
	return fmt.Sprintf("%d-%d", p.Port, p.EndPort)
}

// runCmd executes a command, logging it at Debug level, and returns a wrapped error on failure.
func runCmd(log *slog.Logger, name string, args ...string) error {
	log.Debug("running firewall command", "cmd", name, "args", args)
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("command %s %v: %w (output: %s)", name, args, err, out)
	}
	return nil
}

// runNftScript pipes an nft script to "nft -f -", which accepts the full nft
// syntax including chain type declarations that cannot be passed as plain args.
func runNftScript(log *slog.Logger, script string) error {
	log.Debug("running nft script", "script", script)
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = bytes.NewBufferString(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft script: %w (output: %s)", err, out)
	}
	return nil
}

// ────────────────────────────────────────────────────────────────────────────
// iptables backend
// ────────────────────────────────────────────────────────────────────────────

// IPTablesBackend implements Backend using iptables/ip6tables.
type IPTablesBackend struct {
	Log *slog.Logger
	// Interface restricts rules to packets arriving on this interface.
	// When empty all interfaces are matched.
	Interface string
}

func (b *IPTablesBackend) Name() string { return "iptables" }

// Setup creates the openme chain in both iptables and ip6tables and jumps from
// INPUT into it. When openKnockPort is true it also inserts a rule that accepts
// UDP traffic on udpPort so knock packets can reach the server.
//
// A best-effort Teardown is run first so a server restart after a crash does
// not leave duplicate rules.
//
// See https://openme.merlos.org/docs/configuration/server.html
func (b *IPTablesBackend) Setup(udpPort uint16, openKnockPort bool) error {
	// Best-effort cleanup of any rules left by a previous run.
	_ = b.Teardown(udpPort)

	port := fmt.Sprint(udpPort)
	for _, cmd := range []string{"iptables", "ip6tables"} {
		// Create the openme chain (ignore error if it already exists).
		_ = runCmd(b.Log, cmd, "-N", "openme")

		// Optionally accept knock packets on the SPA UDP port.
		if openKnockPort {
			args := append([]string{"-I", "INPUT"}, ifaceArgs(b.Interface)...)
			args = append(args, "-p", "udp", "--dport", port, "-j", "ACCEPT",
				"-m", "comment", "--comment", "openme-knock")
			if err := runCmd(b.Log, cmd, args...); err != nil {
				return fmt.Errorf("iptables setup (%s): adding knock accept rule: %w", cmd, err)
			}
		}

		// Jump from INPUT into the openme chain.
		args := append([]string{"-A", "INPUT"}, ifaceArgs(b.Interface)...)
		args = append(args, "-j", "openme", "-m", "comment", "--comment", "openme-jump")
		if err := runCmd(b.Log, cmd, args...); err != nil {
			return fmt.Errorf("iptables setup (%s): adding jump rule: %w", cmd, err)
		}
	}
	b.Log.Info("iptables infrastructure rules installed",
		"udp_port", udpPort, "open_knock_port", openKnockPort, "interface", ifaceLogVal(b.Interface))
	return nil
}

// Teardown removes the jump and knock-accept rules from INPUT and deletes the
// openme chain from both iptables and ip6tables. All operations are
// best-effort so Teardown is safe to call even when no rules exist.
//
// See https://openme.merlos.org/docs/configuration/server.html
func (b *IPTablesBackend) Teardown(udpPort uint16) error {
	port := fmt.Sprint(udpPort)
	for _, cmd := range []string{"iptables", "ip6tables"} {
		jumpArgs := append([]string{"-D", "INPUT", "-j", "openme"}, ifaceArgs(b.Interface)...)
		jumpArgs = append(jumpArgs, "-m", "comment", "--comment", "openme-jump")
		_ = runCmd(b.Log, cmd, jumpArgs...)

		knockArgs := append([]string{"-D", "INPUT"}, ifaceArgs(b.Interface)...)
		knockArgs = append(knockArgs, "-p", "udp", "--dport", port, "-j", "ACCEPT",
			"-m", "comment", "--comment", "openme-knock")
		_ = runCmd(b.Log, cmd, knockArgs...)

		_ = runCmd(b.Log, cmd, "-F", "openme")
		_ = runCmd(b.Log, cmd, "-X", "openme")
	}
	b.Log.Info("iptables infrastructure rules removed")
	return nil
}

// SetupDropRules appends a DROP rule for each port to the openme chain so that
// the ports are blocked by default. Per-client ACCEPT rules (added by Open)
// are appended before these DROP rules and therefore take priority.
// All rules are tagged with "openme-drop" for reliable removal.
func (b *IPTablesBackend) SetupDropRules(ports []config.PortRule) error {
	for _, cmd := range []string{"iptables", "ip6tables"} {
		for _, p := range ports {
			args := append([]string{"-A", "openme"}, ifaceArgs(b.Interface)...)
			args = append(args, "-p", p.Proto, "--dport", portDport(p), "-j", "DROP",
				"-m", "comment", "--comment", "openme-drop")
			if err := runCmd(b.Log, cmd, args...); err != nil {
				return fmt.Errorf("iptables drop rule (%s) port %d/%s: %w", cmd, p.Port, p.Proto, err)
			}
		}
	}
	b.Log.Info("iptables drop rules installed", "ports", len(ports))
	return nil
}

// TeardownDropRules removes all DROP rules previously added by SetupDropRules.
// Operations are best-effort; missing rules are silently ignored.
func (b *IPTablesBackend) TeardownDropRules(ports []config.PortRule) error {
	for _, cmd := range []string{"iptables", "ip6tables"} {
		for _, p := range ports {
			args := append([]string{"-D", "openme"}, ifaceArgs(b.Interface)...)
			args = append(args, "-p", p.Proto, "--dport", portDport(p), "-j", "DROP",
				"-m", "comment", "--comment", "openme-drop")
			_ = runCmd(b.Log, cmd, args...)
		}
	}
	b.Log.Info("iptables drop rules removed")
	return nil
}

// Open inserts an ACCEPT rule for each port at the top of the openme chain
// (position 1) so it takes priority over any DROP rules added by SetupDropRules.
func (b *IPTablesBackend) Open(srcIP net.IP, ports []config.PortRule) error {
	cmd := ipTablesCmd(srcIP)
	for _, p := range ports {
		// -I inserts at position 1 (top of chain), before any DROP rules.
		args := append([]string{"-I", "openme", "1"}, ifaceArgs(b.Interface)...)
		args = append(args, "-s", srcIP.String(),
			"-p", p.Proto, "--dport", portDport(p), "-j", "ACCEPT",
			"-m", "comment", "--comment", "openme")
		if err := runCmd(b.Log, cmd, args...); err != nil {
			return err
		}
	}
	return nil
}

// Close deletes the ACCEPT rules previously inserted by Open from the openme chain.
func (b *IPTablesBackend) Close(srcIP net.IP, ports []config.PortRule) error {
	cmd := ipTablesCmd(srcIP)
	for _, p := range ports {
		// Best-effort: ignore errors (rule may already be gone).
		args := append([]string{"-D", "openme"}, ifaceArgs(b.Interface)...)
		args = append(args, "-s", srcIP.String(),
			"-p", p.Proto, "--dport", portDport(p), "-j", "ACCEPT",
			"-m", "comment", "--comment", "openme")
		_ = runCmd(b.Log, cmd, args...)
	}
	return nil
}

// ipTablesCmd returns "iptables" for IPv4 and "ip6tables" for IPv6.
func ipTablesCmd(ip net.IP) string {
	if ip.To4() == nil {
		return "ip6tables"
	}
	return "iptables"
}

// ────────────────────────────────────────────────────────────────────────────
// nftables backend
// ────────────────────────────────────────────────────────────────────────────

// NFTablesBackend implements Backend using nft.
// Rules are added to the "openme" chain inside the "inet filter" table.
type NFTablesBackend struct {
	Log *slog.Logger
	// Interface restricts rules to packets arriving on this interface.
	// When empty all interfaces are matched.
	Interface string
}

func (b *NFTablesBackend) Name() string { return "nft" }

// Setup creates the "openme" chain inside the inet filter table and adds a jump
// from the input chain into it. When openKnockPort is true it also inserts a
// rule that accepts UDP traffic on udpPort so knock packets can reach the server.
//
// A best-effort Teardown is run first so a server restart after a crash does
// not leave duplicate rules.
//
// See https://openme.merlos.org/docs/configuration/server.html
func (b *NFTablesBackend) Setup(udpPort uint16, openKnockPort bool) error {
	// Best-effort cleanup of any rules left by a previous run.
	_ = b.Teardown(udpPort)

	// Ensure the base table and openme chain exist.
	if err := b.ensureChain(); err != nil {
		return err
	}

	// Optionally allow knock packets to reach the server's UDP listener.
	if openKnockPort {
		args := append([]string{"add", "rule", "inet", "filter", "input"}, nftIfaceArgs(b.Interface)...)
		args = append(args, "udp", "dport", fmt.Sprint(udpPort), "accept", "comment", "openme-knock")
		if err := runCmd(b.Log, "nft", args...); err != nil {
			return fmt.Errorf("nft setup: adding knock accept rule: %w", err)
		}
	}

	// Route INPUT traffic through the per-client openme chain.
	args := append([]string{"add", "rule", "inet", "filter", "input"}, nftIfaceArgs(b.Interface)...)
	args = append(args, "jump", "openme", "comment", "openme-jump")
	if err := runCmd(b.Log, "nft", args...); err != nil {
		return fmt.Errorf("nft setup: adding jump rule: %w", err)
	}

	b.Log.Info("nft infrastructure rules installed",
		"udp_port", udpPort, "open_knock_port", openKnockPort, "interface", ifaceLogVal(b.Interface))
	return nil
}

// Teardown removes the infrastructure rules added by Setup and cleans up the
// openme chain. All operations are best-effort; errors are ignored so that
// Teardown is safe to call even when no rules exist.
//
// See https://openme.merlos.org/docs/configuration/server.html
func (b *NFTablesBackend) Teardown(_ uint16) error {
	for _, comment := range []string{"openme-jump", "openme-knock"} {
		script := fmt.Sprintf(
			`nft -a list chain inet filter input 2>/dev/null | `+
				`grep 'comment "%s"' | `+
				`awk '{print $NF}' | `+
				`xargs -r -I{} nft delete rule inet filter input handle {}`,
			comment,
		)
		_ = runCmd(b.Log, "sh", "-c", script)
	}
	// Flush any remaining per-client rules and remove the chain.
	_ = runCmd(b.Log, "nft", "flush", "chain", "inet", "filter", "openme")
	_ = runCmd(b.Log, "nft", "delete", "chain", "inet", "filter", "openme")
	b.Log.Info("nft infrastructure rules removed")
	return nil
}

// SetupDropRules appends a DROP rule for each port to the openme chain.
// Per-client ACCEPT rules (added by Open) appear before the DROP rules
// because they are inserted with "insert rule" (position 0) rather than appended.
// Rules are tagged "openme-drop" for reliable cleanup.
func (b *NFTablesBackend) SetupDropRules(ports []config.PortRule) error {
	if err := b.ensureChain(); err != nil {
		return err
	}
	for _, p := range ports {
		args := append([]string{"add", "rule", "inet", "filter", "openme"}, nftIfaceArgs(b.Interface)...)
		args = append(args, p.Proto, "dport", nftPortDport(p), "drop", "comment", "openme-drop")
		if err := runCmd(b.Log, "nft", args...); err != nil {
			return fmt.Errorf("nft drop rule port %d/%s: %w", p.Port, p.Proto, err)
		}
	}
	b.Log.Info("nft drop rules installed", "ports", len(ports))
	return nil
}

// TeardownDropRules removes the DROP rules tagged "openme-drop" from the
// openme chain. Operations are best-effort; missing rules are silently ignored.
func (b *NFTablesBackend) TeardownDropRules(_ []config.PortRule) error {
	script := `nft -a list chain inet filter openme 2>/dev/null | ` +
		`grep 'comment "openme-drop"' | ` +
		`awk '{print $NF}' | ` +
		`xargs -r -I{} nft delete rule inet filter openme handle {}`
	_ = runCmd(b.Log, "sh", "-c", script)
	b.Log.Info("nft drop rules removed")
	return nil
}

// Open adds nft accept rules for each port at the top of the openme chain
// ("insert rule") so they take priority over any DROP rules added by SetupDropRules.
func (b *NFTablesBackend) Open(srcIP net.IP, ports []config.PortRule) error {
	// Ensure the table and chain exist (idempotent).
	if err := b.ensureChain(); err != nil {
		return err
	}
	family := nftFamily(srcIP)
	for _, p := range ports {
		// "insert rule" prepends at position 0, before any existing DROP rules.
		// Each word must be a separate argument — exec.Command does not use a shell.
		args := append([]string{"insert", "rule", "inet", "filter", "openme"}, nftIfaceArgs(b.Interface)...)
		args = append(args, family, "saddr", srcIP.String(),
			p.Proto, "dport", nftPortDport(p), "accept", "comment", "openme")
		if err := runCmd(b.Log, "nft", args...); err != nil {
			return err
		}
	}
	return nil
}

// Close flushes all rules in the openme chain for the given source IP.
// Note: nft does not support per-rule deletion by content easily, so we
// flush the handle. A production deployment may track handles for precision.
func (b *NFTablesBackend) Close(srcIP net.IP, ports []config.PortRule) error {
	// List rules, find handles matching the IP, delete them.
	// For simplicity we use a shell pipeline here; a full nft library
	// (e.g. google/nftables) would be used in production.
	for _, p := range ports {
		pattern := fmt.Sprintf(`saddr %s %s dport %s accept comment "openme"`, srcIP.String(), p.Proto, nftPortDport(p))
		interfaceFilter := ""
		if b.Interface != "" {
			interfaceFilter = "grep -F -- " + shellQuote(`iifname "`+b.Interface+`"`) + " | "
		}
		script := `nft -a list chain inet filter openme 2>/dev/null | ` + interfaceFilter +
			`grep -F -- ` + shellQuote(pattern) + ` | ` +
			`awk '{print $NF}' | xargs -r -I{} nft delete rule inet filter openme handle {}`
		_ = runCmd(b.Log, "sh", "-c", script)
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

// ensureChain creates the inet filter table, the base input chain (if absent),
// and the openme chain if they do not exist. The input chain is created with
// type filter hook input so rules added to it take effect immediately.
func (b *NFTablesBackend) ensureChain() error {
	// Create table and openme chain; ignore "already exists" errors.
	_ = runCmd(b.Log, "nft", "add", "table", "inet", "filter")
	_ = runCmd(b.Log, "nft", "add", "chain", "inet", "filter", "openme")

	// Create the base input hook-chain only if it doesn't already exist.
	// nft errors if you re-declare a base chain with type/hook/priority, so we
	// probe first with "nft list chain" before attempting creation.
	probe := exec.Command("nft", "list", "chain", "inet", "filter", "input")
	if err := probe.Run(); err != nil {
		// Chain absent — create it with a hook so rules can be added to it.
		_ = runNftScript(b.Log,
			"add chain inet filter input { type filter hook input priority 0; }\n")
	}
	return nil
}

// nftFamily returns the nft address family string for an IP.
func nftFamily(ip net.IP) string {
	if ip.To4() == nil {
		return "ip6"
	}
	return "ip"
}
