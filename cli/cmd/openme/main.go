// Command openme is a Single Packet Authentication (SPA) tool for temporarily
// opening firewall ports using ephemeral ECDH + Ed25519 authenticated knock packets.
//
// Usage:
//
//	openme serve                              # start the server
//	openme sessions                           # show active sessions and last-seen history
//	openme knock                              # knock using the default profile
//	openme knock home                         # knock using the 'home' profile
//	openme knock --check                      # knock, then verify the health port
//	openme knock --continuous                 # knock every 25 s until Ctrl-C
//	openme knock --continuous --interval 60s  # knock every 60 s until Ctrl-C
//	openme knock --continuous --check         # knock + health-check every 25 s
//	openme status [profile]                   # check if server is reachable
//	openme add <name>                         # register a new client on the server
//	openme add <name> --qr                    # also display a QR code
//	openme list                               # list all registered clients
//	openme revoke <name>                      # revoke a client key
//	openme --version                          # print CLI version and exit
//	openme -v                                 # shorthand for --version
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/merlos/openme/cli/internal/client"
	"github.com/merlos/openme/cli/internal/config"
	internlcrypto "github.com/merlos/openme/cli/internal/crypto"
	"github.com/merlos/openme/cli/internal/firewall"
	"github.com/merlos/openme/cli/internal/health"
	"github.com/merlos/openme/cli/internal/qr"
	"github.com/merlos/openme/cli/internal/server"
	pkgVersion "github.com/merlos/openme/cli/pkg/version"
	"github.com/spf13/cobra"
)

const defaultServerConfigPath = "/etc/openme/config.yaml"

var (
	serverConfigPath string
	clientConfigPath string
	logLevel         string
	showVersion      bool
)

var (
	notifyContext = signal.NotifyContext
	sleep         = time.Sleep
	knock         = client.Knock
	healthCheck   = checkHealth
)

var runServer = func(ctx context.Context, opts *server.Options) error {
	return server.New(opts).Run(ctx)
}

func main() {
	root := &cobra.Command{
		Use:   "openme",
		Short: "Single Packet Authentication firewall knocking tool",
		Long: `openme implements SPA (Single Packet Authentication) using ephemeral
Curve25519 ECDH key exchange, ChaCha20-Poly1305 encryption and Ed25519 signatures
to securely and stealthily open firewall ports.`,
	}

	root.PersistentFlags().StringVar(&serverConfigPath, "config", defaultServerConfigPath, "server config file path")
	root.PersistentFlags().StringVar(&clientConfigPath, "client-config", config.DefaultClientConfigPath(), "client config file path")
	root.PersistentFlags().StringVar(&logLevel, "log-level", "info", "log level (debug, info, warn, error)")
	root.PersistentFlags().BoolVarP(&showVersion, "version", "v", false, "print version and exit")

	root.Run = func(cmd *cobra.Command, args []string) {
		if showVersion {
			fmt.Printf("openme CLI v%s (%s-%s) || openme.merlos.org\n", pkgVersion.Version, runtime.GOOS, runtime.GOARCH)
			return
		}
		_ = cmd.Help()
	}

	root.AddGroup(
		&cobra.Group{ID: "server", Title: "Server commands:"},
		&cobra.Group{ID: "client", Title: "Client commands:"},
	)

	root.AddCommand(
		newInitCmd(),
		newHealthInitCmd(),
		newServeCmd(),
		newSessionsCmd(),
		newAddCmd(),
		newListCmd(),
		newRevokeCmd(),
		newKnockCmd(),
		newStatusCmd(),
		newProfilesCmd(),
	)

	// Silence the usage block on every error. Each command's RunE is wrapped
	// with withHelpHint which appends a concise --help hint instead.
	for _, sub := range root.Commands() {
		sub.SilenceUsage = true
	}

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// newLogger creates a slog.Logger at the configured level.
func newLogger() *slog.Logger {
	var level slog.Level
	switch logLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// withHelpHint wraps a cobra RunE function so that every returned error is
// annotated with a concise --help hint. SilenceUsage is set on all subcommands
// in main() so cobra never dumps the full usage block on failure.
func withHelpHint(runE func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if err := runE(cmd, args); err != nil {
			return fmt.Errorf("%w\n\nFor more details run: openme %s --help", err, cmd.Name())
		}
		return nil
	}
}

// ────────────────────────────────────────────────────────────────────────────
// openme serve
// ────────────────────────────────────────────────────────────────────────────

// ────────────────────────────────────────────────────────────────────────────
// openme sessions
// ────────────────────────────────────────────────────────────────────────────

// newSessionsCmd creates the `openme sessions` command.
func newSessionsCmd() *cobra.Command {
	var stateFile string
	var watch bool

	cmd := &cobra.Command{
		Use:     "sessions",
		GroupID: "server",
		Short:   "Show active client sessions and last-seen history",
		Long: `Display which clients currently have open firewall rules and when their
allowance expires, plus the last knock time for all other registered clients.

Requires 'openme serve' to be running with a matching --state-file path.

Examples:
  openme sessions
  openme sessions --state-file /run/openme/sessions.json
  openme sessions --watch`,
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			return runSessions(stateFile, watch)
		}),
	}
	cmd.Flags().StringVar(&stateFile, "state-file", defaultStateFilePath,
		"path to the session state file written by 'openme serve'")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "refresh every second until interrupted")
	return cmd
}

// runSessions reads the server state file and prints a formatted session table.
func runSessions(stateFile string, watch bool) error {
	if watch {
		ctx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			// Move cursor to start of line and clear screen on repeated prints.
			fmt.Print("\033[H\033[2J")
			if err := printSessions(stateFile); err != nil {
				fmt.Fprintf(os.Stderr, "warning: %v\n", err)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	}
	return printSessions(stateFile)
}

// printSessions reads the state file and renders the two-section table.
func printSessions(stateFile string) error {
	st, err := firewall.ReadState(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Printf("No session state found at %s\n", stateFile)
			fmt.Println("Make sure 'openme serve' is running with --state-file pointing to the same path.")
			return nil
		}
		return fmt.Errorf("reading session state: %w", err)
	}

	now := time.Now()
	fmt.Printf("Session state as of %s\n\n", now.Format("2006-01-02 15:04:05"))

	// ── Active sessions ────────────────────────────────────────────────────
	fmt.Println("ACTIVE SESSIONS")
	fmt.Println(strings.Repeat("─", 76))
	if len(st.ActiveSessions) == 0 {
		fmt.Println("  (none)")
	} else {
		fmt.Printf("  %-18s %-20s %-18s %-16s %s\n",
			"CLIENT", "IP", "PORTS", "OPENED", "EXPIRES IN")
		fmt.Println(" ", strings.Repeat("─", 74))
		// Sort by opened time, newest first.
		sorted := make([]firewall.SessionEntry, len(st.ActiveSessions))
		copy(sorted, st.ActiveSessions)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].OpenedAt.After(sorted[j].OpenedAt)
		})
		for _, s := range sorted {
			portStr := formatPorts(s.Ports)
			remaining := time.Until(s.ExpiresAt)
			var expiresIn string
			if remaining <= 0 {
				expiresIn = "expiring…"
			} else {
				expiresIn = formatDuration(remaining)
			}
			fmt.Printf("  %-18s %-20s %-18s %-16s %s\n",
				s.ClientName, s.IP, portStr,
				s.OpenedAt.Format("15:04:05"),
				expiresIn,
			)
		}
	}

	// ── Last seen (clients with no active session) ─────────────────────────
	inactive := inactiveLastSeen(st)
	fmt.Println()
	fmt.Println("LAST SEEN (no active session)")
	fmt.Println(strings.Repeat("─", 76))
	if len(inactive) == 0 {
		fmt.Println("  (none)")
	} else {
		fmt.Printf("  %-18s %-22s %s\n", "CLIENT", "LAST KNOCK", "AGO")
		fmt.Println(" ", strings.Repeat("─", 74))
		// Sort by last-seen time, most recent first.
		type row struct {
			name string
			t    time.Time
		}
		rows := make([]row, 0, len(inactive))
		for n, t := range inactive {
			rows = append(rows, row{n, t})
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].t.After(rows[j].t) })
		for _, r := range rows {
			fmt.Printf("  %-18s %-22s %s\n",
				r.name,
				r.t.Format("2006-01-02 15:04:05"),
				formatDuration(now.Sub(r.t))+" ago",
			)
		}
	}
	fmt.Println()
	return nil
}

// inactiveLastSeen returns the subset of LastSeen entries whose client is not
// currently represented in ActiveSessions.
func inactiveLastSeen(st firewall.ServerState) map[string]time.Time {
	active := make(map[string]struct{}, len(st.ActiveSessions))
	for _, s := range st.ActiveSessions {
		active[s.ClientName] = struct{}{}
	}
	out := make(map[string]time.Time)
	for name, t := range st.LastSeen {
		if _, ok := active[name]; !ok {
			out[name] = t
		}
	}
	return out
}

// formatPorts returns a short comma-separated port list, e.g. "22/tcp, 443/tcp".
func formatPorts(ports []firewall.SessionPortRule) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		if p.EndPort > 0 && p.EndPort != p.Port {
			parts[i] = fmt.Sprintf("%d-%d/%s", p.Port, p.EndPort, p.Proto)
		} else {
			parts[i] = fmt.Sprintf("%d/%s", p.Port, p.Proto)
		}
	}
	s := strings.Join(parts, ", ")
	if len(s) > 17 {
		s = s[:14] + "…"
	}
	return s
}

// formatDuration renders a duration as a human-readable string, e.g. "28s", "5m12s".
func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d.Minutes())
		s := int(d.Seconds()) % 60
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// ────────────────────────────────────────────────────────────────────────────
// openme init
// ────────────────────────────────────────────────────────────────────────────

// validateInterface checks whether iface is a known network interface on this host.
// When iface is empty it returns nil (the server will apply rules to all interfaces).
// On failure it returns an error listing the currently available interface names.
func validateInterface(iface string) error {
	if iface == "" {
		return nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("listing network interfaces: %w", err)
	}
	var names []string
	for _, i := range ifaces {
		if i.Name == iface {
			return nil
		}
		names = append(names, i.Name)
	}
	sort.Strings(names)
	return fmt.Errorf("network interface %q not found\nAvailable interfaces: %s",
		iface, strings.Join(names, ", "))
}

// newInitCmd creates the `openme init` command.
func newInitCmd() *cobra.Command {
	var (
		force           bool
		serverHost      string
		udpPort         uint16
		firewallBackend string
		iface           string
	)

	cmd := &cobra.Command{
		Use:     "init",
		GroupID: "server",
		Short:   "Initialise a new openme server configuration",
		Long: `Generate a fresh Curve25519 keypair and write a default server config.

By default the config is written to /etc/openme/config.yaml.
Use --config to override the path.

Example:
  sudo openme init --server myserver.example.com
  sudo openme init --server 1.2.3.4 --firewall iptables --port 9999
  sudo openme init --server 1.2.3.4 --interface eth0`,
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			if serverHost == "" {
				return fmt.Errorf(
					"--server is required\n\nProvide the public hostname or IP address of this server:\n  openme init --server myserver.example.com\n  openme init --server 1.2.3.4",
				)
			}
			return runInit(force, serverHost, udpPort, firewallBackend, iface)
		}),
	}

	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing config without prompting")
	cmd.Flags().StringVar(&serverHost, "server", "", "public hostname or IP of this server (required)")
	cmd.Flags().Uint16Var(&udpPort, "port", 54154, "UDP (and TCP health) port")
	cmd.Flags().StringVar(&firewallBackend, "firewall", "nft", "firewall backend: nft or iptables")
	cmd.Flags().StringVar(&iface, "interface", "", "restrict firewall rules to this network interface (default: all interfaces)")

	return cmd
}

// saveAnnotatedServerConfig writes the server config to path with inline
// documentation comments, creating parent directories as needed.
// The file is written with 0600 permissions since it contains a private key.
func saveAnnotatedServerConfig(path string, cfg *config.ServerConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	// Build the interface line: uncommented when an interface is configured,
	// otherwise show a commented-out example.
	ifaceLine := "  # interface: eth0  # If not specified, defaults to all interfaces."
	if cfg.Server.Interface != "" {
		ifaceLine = "  interface: " + cfg.Server.Interface + "  # Network interface for firewall rules."
	}

	tmpl := `# openme server configuration
# Reference: https://openme.merlos.org/docs/configuration/server.html

server:
  # Public hostname or IP of this server.
  # Embedded in client config files generated by 'openme add'.
  host: %s

  udp_port: %d      # UDP port that receives knock packets
  health_port: %d   # TCP port used by 'openme status'

  # Firewall backend: "nft" (nftables) or "iptables"
  firewall: %s

  # How long a firewall rule stays open after a valid knock (e.g. 30s, 1m)
  knock_timeout: %s

  # Maximum accepted age of a knock timestamp — defends against replay attacks
  # Must be ≥ knock_timeout. (e.g. 60s, 2m)
  replay_window: %s

  # Set to false if your existing firewall already opens the knock port
  open_knock_port: true

  # When true, installs DROP rules for all ports managed by openme so those
  # ports are blocked by default. Per-client ACCEPT rules (added on each knock)
  # take priority and allow authenticated clients through.
  # Set to false (default) if your base firewall policy already drops these ports.
  #drop_ports: false

%s

  # Server Curve25519 keypair — keep private_key secret (chmod 600)
  private_key: %s
  public_key:  %s

  # Separate Ed25519 identity for the authenticated TLS health service.
  health_private_key: %s
  health_public_key: %s

# Named port groups available to clients.
# Port spec syntax:
#   22/tcp        — single port, TCP only
#   53/udp        — single port, UDP only
#   80            — single port, both TCP and UDP
#   8080-8090/tcp — port range, TCP only
#   8080-8090     — port range, both TCP and UDP
#
# The "default" group is used for clients whose allowed_ports is empty.
ports:
  default:
    - 22/tcp   # SSH

# Registered clients. Use 'openme add <name>' to register a new client.
# Example entry (generated automatically by 'openme add'):
#
#   clients:
#     alice:
#       ed25519_pubkey: "<base64-encoded-public-key>"
#       allowed_ports: [default]          # use the "default" group
#     bob:
#       ed25519_pubkey: "<base64-encoded-public-key>"
#       allowed_ports: [default, 443/tcp] # default group + HTTPS
#       expires: "2027-01-01T00:00:00Z"   # optional key expiry
#
# Manage clients with the CLI:
#   openme add <name>     — register a new client
#   openme revoke <name>  — remove a client
#
# NOTE: Comments above this line are preserved by 'openme add'/'openme revoke'.
#       Comments inside the clients block below are NOT preserved — they will
#       be removed the next time a client is added or revoked.
clients: {}
`
	content := fmt.Sprintf(tmpl,
		cfg.Server.Host,
		cfg.Server.UDPPort,
		cfg.Server.HealthPort,
		cfg.Server.Firewall,
		cfg.Server.KnockTimeout.String(),
		cfg.Server.ReplayWindow.String(),
		ifaceLine,
		cfg.Server.PrivateKey,
		cfg.Server.PublicKey,
		cfg.Server.HealthPrivateKey,
		cfg.Server.HealthPublicKey,
	)
	return os.WriteFile(path, []byte(content), 0o600)
}

// runInit generates a new server config with fresh cryptographic keys.
// It refuses to overwrite an existing config unless --force is given.
func runInit(force bool, serverHost string, udpPort uint16, firewallBackend, iface string) error {
	// Validate firewall backend early so we fail before writing anything.
	if _, err := firewall.NewBackend(firewallBackend, slog.Default(), ""); err != nil {
		return err
	}

	// Validate the interface (if specified) before writing anything.
	if err := validateInterface(iface); err != nil {
		return err
	}

	// Refuse to clobber an existing config unless explicitly asked.
	if _, err := os.Stat(serverConfigPath); err == nil && !force {
		return fmt.Errorf(
			"config already exists at %s\nUse --force to overwrite, or 'openme add' to register new clients.\n\nRun 'openme init --help' for more details.",
			serverConfigPath,
		)
	}

	// Generate a fresh Curve25519 keypair for the server.
	kp, err := internlcrypto.GenerateCurve25519KeyPair()
	if err != nil {
		return fmt.Errorf("generating server keypair: %w", err)
	}

	healthKP, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		return fmt.Errorf("generating health identity: %w", err)
	}
	cfg := config.DefaultServerConfig()
	cfg.Server.HealthPrivateKey = internlcrypto.EncodeKey(healthKP.PrivateKey.Seed())
	cfg.Server.HealthPublicKey = internlcrypto.EncodeKey(healthKP.PublicKey)
	cfg.Server.UDPPort = udpPort
	cfg.Server.HealthPort = udpPort
	cfg.Server.Firewall = firewallBackend
	cfg.Server.Interface = iface
	cfg.Server.PrivateKey = internlcrypto.EncodeKey(kp.PrivateKey[:])
	cfg.Server.PublicKey = internlcrypto.EncodeKey(kp.PublicKey[:])
	cfg.Server.Host = serverHost

	if err := saveAnnotatedServerConfig(serverConfigPath, cfg); err != nil {
		return fmt.Errorf("writing server config: %w", err)
	}

	ifaceDesc := "all (no interface filter)"
	if iface != "" {
		ifaceDesc = iface
	}
	fmt.Printf(`openme server initialised successfully!

  Config:    %s
  Server:    %s
  UDP port:  %d
  Firewall:  %s
  Interface: %s

  Public key (share with clients):
    %s

Next steps:
  1. Register your first client:
       sudo openme add <name>

  2. Start the server:
       sudo openme serve

  3. (Optional) Install as a systemd service:
       sudo systemctl enable --now openme

`, serverConfigPath, serverHost, udpPort, firewallBackend, ifaceDesc, cfg.Server.PublicKey)

	return nil
}

// newHealthInitCmd provisions a TLS identity for configurations created by
// older versions without altering the existing knock key or client list.
func newHealthInitCmd() *cobra.Command {
	return &cobra.Command{
		Use: "health-init", GroupID: "server", Short: "Add a TLS health identity to an existing server config",
		Args: cobra.NoArgs,
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			kp, err := internlcrypto.GenerateEd25519KeyPair()
			if err != nil {
				return err
			}
			pub := internlcrypto.EncodeKey(kp.PublicKey)
			if err := config.AddHealthIdentity(serverConfigPath, internlcrypto.EncodeKey(kp.PrivateKey.Seed()), pub); err != nil {
				return err
			}
			fmt.Printf("Health identity added. Restart the server and securely add this server_health_pubkey to existing client profiles:\n%s\n", pub)
			return nil
		}),
	}
}

// ────────────────────────────────────────────────────────────────────────────
// openme serve
// ────────────────────────────────────────────────────────────────────────────

const defaultStateFilePath = "/run/openme/sessions.json"

func newServeCmd() *cobra.Command {
	var (
		stateFile string
		iface     string
	)

	cmd := &cobra.Command{
		Use:     "serve",
		GroupID: "server",
		Short:   "Start the openme SPA server",
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			return runServe(stateFile, iface)
		}),
	}
	cmd.Flags().StringVar(&stateFile, "state-file", defaultStateFilePath,
		"path to write live session state (read by 'openme sessions')")
	cmd.Flags().StringVar(&iface, "interface", "",
		"restrict firewall rules to this network interface (overrides config; default: all interfaces)")
	return cmd
}

func runServe(stateFile, ifaceOverride string) error {
	log := newLogger()

	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		return fmt.Errorf("loading server config: %w", err)
	}

	// Resolve effective interface: CLI flag overrides config file.
	iface := cfg.Server.Interface
	if ifaceOverride != "" {
		iface = ifaceOverride
	}

	// Validate the interface exists before doing anything else.
	if err := validateInterface(iface); err != nil {
		return err
	}

	privKeyBytes, err := internlcrypto.DecodeKey(cfg.Server.PrivateKey)
	if err != nil {
		return fmt.Errorf("decoding server private key: %w", err)
	}
	var privKey [internlcrypto.Curve25519KeySize]byte
	copy(privKey[:], privKeyBytes)

	// Build client records from config.
	clients, err := buildClientRecords(cfg)
	if err != nil {
		return err
	}

	var healthCert *tls.Certificate
	if cfg.Server.HealthPrivateKey != "" || cfg.Server.HealthPublicKey != "" {
		key, err := internlcrypto.DecodeKey(cfg.Server.HealthPrivateKey)
		if err != nil || (len(key) != ed25519.SeedSize && len(key) != ed25519.PrivateKeySize) {
			return fmt.Errorf("invalid health private key")
		}
		defer func() {
			for i := range key {
				key[i] = 0
			}
		}()
		pub, err := internlcrypto.DecodeKey(cfg.Server.HealthPublicKey)
		if err != nil || !ed25519.NewKeyFromSeed(key[:ed25519.SeedSize]).Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(pub)) {
			return fmt.Errorf("invalid or mismatched health public key")
		}
		cert, err := health.Certificate(key)
		for i := range key {
			key[i] = 0
		}
		if err != nil {
			return err
		}
		healthCert = &cert
	} else {
		log.Warn("TLS health service disabled: configure a health identity; existing knocks remain available")
	}

	// Set up firewall manager.
	fw, err := firewall.NewBackend(cfg.Server.Firewall, log, iface)
	if err != nil {
		return err
	}
	openKnockPort := cfg.Server.OpenKnockPort == nil || *cfg.Server.OpenKnockPort
	if err := fw.Setup(cfg.Server.UDPPort, openKnockPort); err != nil {
		return fmt.Errorf("firewall setup: %w", err)
	}

	// If drop_ports is enabled, install DROP rules for every port managed by
	// openme so those ports are blocked by default. Per-client ACCEPT rules
	// (added by fwMgr.Open on each knock) appear before the DROPs in the chain
	// and therefore take priority.
	dropPorts := cfg.Server.DropPorts != nil && *cfg.Server.DropPorts
	if dropPorts {
		allPorts, err := allManagedPorts(cfg)
		if err != nil {
			return fmt.Errorf("computing managed ports for drop_ports: %w", err)
		}
		if err := fw.SetupDropRules(allPorts); err != nil {
			return fmt.Errorf("firewall drop rules setup: %w", err)
		}
		log.Info("drop_ports enabled", "ports", len(allPorts))
	}

	fwMgr := firewall.NewManager(fw, cfg.Server.KnockTimeout.Duration, stateFile, log)

	serverOptions := &server.Options{
		UDPPort:           cfg.Server.UDPPort,
		HealthPort:        cfg.Server.HealthPort,
		HealthCertificate: healthCert,
		HealthGrant: func(name string, ip net.IP) (time.Time, bool) {
			return fwMgr.HealthExpiry(name, ip, cfg.Server.HealthPort)
		},
		ServerPrivKey: privKey,
		ReplayWindow:  cfg.Server.ReplayWindow.Duration,
		Clients:       clients,
		Interface:     iface,
		Log:           log,
		OnKnock: func(clientName string, srcIP, targetIP net.IP, ports []server.PortRule) {
			cfgPorts := make([]config.PortRule, len(ports))
			for i, p := range ports {
				cfgPorts[i] = config.PortRule{Port: p.Port, Proto: p.Proto, EndPort: p.EndPort}
			}
			if err := fwMgr.Open(clientName, targetIP, cfgPorts); err != nil {
				log.Error("opening firewall", "err", err)
			} else {
				log.Info("firewall: IP added", "client", clientName, "ip", targetIP)
			}
		},
	}

	ctx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serverErr := runServer(ctx, serverOptions)
	fwMgr.CloseAll(context.Background())
	if dropPorts {
		allPorts, err := allManagedPorts(cfg)
		if err != nil {
			log.Warn("computing managed ports for drop_ports teardown", "err", err)
		} else if err := fw.TeardownDropRules(allPorts); err != nil {
			log.Warn("firewall drop rules teardown", "err", err)
		}
	}
	if err := fw.Teardown(cfg.Server.UDPPort); err != nil {
		log.Warn("firewall teardown", "err", err)
	}
	if serverErr != nil {
		return fmt.Errorf("server error: %w", serverErr)
	}
	return nil
}

// buildClientRecords converts config.ClientEntry map into server.ClientRecord slice.
// The health port (TCP) is automatically prepended to every client's port list
// unless the client has DisableHealthPort set to true. This ensures openme status
// works after a successful knock without any special-casing in the server.
func buildClientRecords(cfg *config.ServerConfig) ([]*server.ClientRecord, error) {
	var records []*server.ClientRecord
	seenKeys := make(map[string]string)
	for name, entry := range cfg.Clients {
		pubKeyBytes, err := internlcrypto.DecodeKey(entry.Ed25519PubKey)
		if err != nil {
			return nil, fmt.Errorf("client %q: decoding ed25519 pubkey: %w", name, err)
		}
		if len(pubKeyBytes) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("client %q: invalid ed25519 public key length", name)
		}
		if previous, ok := seenKeys[string(pubKeyBytes)]; ok {
			return nil, fmt.Errorf("clients %q and %q share an ed25519 public key", previous, name)
		}
		seenKeys[string(pubKeyBytes)] = name
		ports, err := config.EffectivePorts(cfg.Ports, entry)
		if err != nil {
			// Unknown port group — warn and skip this client so the server still starts.
			fmt.Fprintf(os.Stderr, "warning: client %q skipped: %v\n", name, err)
			continue
		}
		srvPorts := make([]server.PortRule, 0, len(ports)+1)

		// Prepend the health port so its allow rule follows the client's other
		// ports. Base firewall filtering must be configured separately.
		if !entry.DisableHealthPort {
			srvPorts = append(srvPorts, server.PortRule{
				Port:  cfg.Server.HealthPort,
				Proto: "tcp",
			})
		}

		for _, p := range ports {
			srvPorts = append(srvPorts, server.PortRule{Port: p.Port, Proto: p.Proto, EndPort: p.EndPort})
		}
		records = append(records, &server.ClientRecord{
			Name:              name,
			Ed25519PubKey:     ed25519.PublicKey(pubKeyBytes),
			Ports:             srvPorts,
			Expires:           entry.Expires,
			DisableHealthPort: entry.DisableHealthPort,
		})
	}
	return records, nil
}

// allManagedPorts returns the deduplicated union of every port rule across all
// named port groups and every client's inline port specs. This is used to
// install DROP rules when drop_ports is enabled, ensuring every port that
// openme can open is blocked by default.
func allManagedPorts(cfg *config.ServerConfig) ([]config.PortRule, error) {
	seen := make(map[string]struct{})
	var result []config.PortRule

	addRule := func(r config.PortRule) {
		key := fmt.Sprintf("%d-%d/%s", r.Port, r.EndPort, r.Proto)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			result = append(result, r)
		}
	}

	// The health listener is also a managed port, even when it is not in a group.
	if cfg.Server.HealthPort != 0 {
		addRule(config.PortRule{Port: cfg.Server.HealthPort, Proto: "tcp"})
	}

	// Expand every named port group.
	for groupName, specs := range cfg.Ports {
		for _, spec := range specs {
			rules, err := config.ExpandPortSpec(spec)
			if err != nil {
				return nil, fmt.Errorf("port group %q spec %q: %w", groupName, spec, err)
			}
			for _, r := range rules {
				addRule(r)
			}
		}
	}

	// Expand every client's inline port specs (group names are already covered above).
	for _, entry := range cfg.Clients {
		for _, spec := range entry.AllowedPorts {
			// Skip group references — they're already expanded above.
			if _, isGroup := cfg.Ports[string(spec)]; isGroup {
				continue
			}
			rules, err := config.ExpandPortSpec(spec)
			if err != nil {
				// Non-fatal: skip malformed inline specs at serve time.
				continue
			}
			for _, r := range rules {
				addRule(r)
			}
		}
	}

	return result, nil
}

// ────────────────────────────────────────────────────────────────────────────
// openme knock [profile]
// ────────────────────────────────────────────────────────────────────────────

func newKnockCmd() *cobra.Command {
	var (
		targetIP   string
		continuous bool
		interval   time.Duration
		check      bool
	)

	cmd := &cobra.Command{
		Use:     "knock [profile]",
		GroupID: "client",
		Short:   "Send a knock packet to open a firewall port",
		Long: `Send a single SPA knock packet (or knock continuously).

By default a single knock is sent. Use --continuous to keep knocking at regular
intervals (default 25 s) — useful when knock_timeout is short or to maintain
continuous access. Press Ctrl-C to stop.

Use --check to authenticate the health service and report grant expiry after each knock.

Examples:
  openme knock                              # single knock, default profile
  openme knock home                         # single knock, 'home' profile
  openme knock --check                      # knock, then verify the health port
  openme knock home --check                 # knock 'home', then verify health
  openme knock --continuous                 # knock every 25 s until Ctrl-C
  openme knock --continuous --interval 60s  # knock every 60 s until Ctrl-C
  openme knock home --continuous --interval 30s --check  # knock + health-check every 30 s
  openme knock --ip 203.0.113.5             # open firewall for a specific IP`,
		Args: cobra.MaximumNArgs(1),
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			profileName := ""
			if len(args) > 0 {
				profileName = args[0]
			}
			if continuous {
				return runKnockContinuous(profileName, targetIP, interval, check)
			}
			if err := runKnock(profileName, targetIP); err != nil {
				return err
			}
			if check {
				return runPostKnockCheck(profileName)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&targetIP, "ip", "0.0.0.0", "target IP to open the firewall for (0.0.0.0 = source IP)")
	cmd.Flags().BoolVar(&continuous, "continuous", false, "keep knocking at regular intervals until Ctrl-C")
	cmd.Flags().DurationVar(&interval, "interval", 25*time.Second, "interval between knocks in continuous mode")
	cmd.Flags().BoolVar(&check, "check", false, "authenticate the health service and report grant expiry")
	return cmd
}

func runKnock(profileName, targetIPStr string) error {
	cfg, err := config.LoadClientConfig(clientConfigPath)
	if err != nil {
		return fmt.Errorf("loading client config: %w", err)
	}

	profile, err := config.GetProfile(cfg, profileName)
	if err != nil {
		return err
	}

	serverPubBytes, err := internlcrypto.DecodeKey(profile.ServerPubKey)
	if err != nil {
		return fmt.Errorf("decoding server pubkey: %w", err)
	}
	var serverPub [internlcrypto.Curve25519KeySize]byte
	copy(serverPub[:], serverPubBytes)

	privKeyBytes, err := internlcrypto.DecodeKey(profile.PrivateKey)
	if err != nil {
		return fmt.Errorf("decoding client private key: %w", err)
	}

	targetIP := net.ParseIP(targetIPStr)

	opts := &client.KnockOptions{
		ServerHost:             profile.ServerHost,
		ServerUDPPort:          profile.ServerUDPPort,
		ServerCurve25519PubKey: serverPub,
		ClientEd25519PrivKey:   ed25519.PrivateKey(privKeyBytes),
		TargetIP:               targetIP,
	}

	fmt.Printf("Knocking %s:%d ...\n", profile.ServerHost, profile.ServerUDPPort)
	if err := knock(opts); err != nil {
		return fmt.Errorf("knock failed: %w", err)
	}
	fmt.Println("Knock sent.")

	if profile.PostKnock != "" {
		fmt.Printf("Running post-knock: %s\n", profile.PostKnock)
		c := exec.Command("sh", "-c", profile.PostKnock)
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		c.Stdin = os.Stdin
		return c.Run()
	}
	return nil
}

func checkHealth(profile *config.Profile, timeout time.Duration) (health.Status, error) {
	pin, err := internlcrypto.DecodeKey(profile.ServerHealthPubKey)
	if err != nil {
		return health.Status{}, fmt.Errorf("invalid health public key")
	}
	private, err := internlcrypto.DecodeKey(profile.PrivateKey)
	if err != nil {
		return health.Status{}, fmt.Errorf("invalid client private key")
	}
	defer func() {
		for i := range private {
			private[i] = 0
		}
	}()
	port := profile.ServerHealthPort
	if port == 0 {
		port = profile.ServerUDPPort
	}
	return health.Check(net.JoinHostPort(profile.ServerHost, fmt.Sprint(port)), pin, private, timeout)
}

func printHealth(profile *config.Profile) error {
	status, err := healthCheck(profile, 3*time.Second)
	if err != nil {
		return fmt.Errorf("authenticated health check failed: %w", err)
	}
	fmt.Printf("✓ Health grant active until %s (%s remaining).\n", status.ExpiresAt.UTC().Format(time.RFC3339Nano), status.Remaining)
	return nil
}

// runPostKnockCheck loads the profile and checks the health port after a knock.
// It waits briefly for the firewall rule to propagate before connecting.
func runPostKnockCheck(profileName string) error {
	cfg, err := config.LoadClientConfig(clientConfigPath)
	if err != nil {
		return err
	}
	profile, err := config.GetProfile(cfg, profileName)
	if err != nil {
		return err
	}
	fmt.Println("Waiting for firewall rule to propagate...")
	sleep(500 * time.Millisecond)
	return printHealth(profile)
}

// runKnockContinuous sends a knock every interval until SIGINT/SIGTERM.
// If check is true a TCP health check is performed after each knock.
func runKnockContinuous(profileName, targetIPStr string, interval time.Duration, check bool) error {
	ctx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("Continuous knock mode — interval %s.  Press Ctrl-C to stop.\n", interval)

	doKnock := func() {
		if err := runKnock(profileName, targetIPStr); err != nil {
			fmt.Fprintf(os.Stderr, "Knock error: %v\n", err)
			return
		}
		if check {
			cfg, err := config.LoadClientConfig(clientConfigPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Loading client config: %v\n", err)
				return
			}
			profile, err := config.GetProfile(cfg, profileName)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Getting profile: %v\n", err)
				return
			}
			sleep(500 * time.Millisecond)
			if err := printHealth(profile); err != nil {
				fmt.Fprintf(os.Stderr, "Health check error: %v\n", err)
			}
		}
	}

	// Knock immediately on start, then on every tick.
	doKnock()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			fmt.Println("Stopped.")
			return nil
		case t := <-ticker.C:
			fmt.Printf("[%s] ", t.Format(time.TimeOnly))
			doKnock()
		}
	}
}

// ────────────────────────────────────────────────────────────────────────────
// openme status [profile]
// ────────────────────────────────────────────────────────────────────────────

func newStatusCmd() *cobra.Command {
	var knockFirst bool

	cmd := &cobra.Command{
		Use:     "status [profile]",
		GroupID: "client",
		Short:   "Check an authenticated health grant and its expiry",
		Long: `Check an active firewall grant using the authenticated TLS health service.

Running openme status without --knock requires an active grant for this client
and connecting IP. Use --knock to send a knock before checking.`,

		Args: cobra.MaximumNArgs(1),
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			profileName := ""
			if len(args) > 0 {
				profileName = args[0]
			}
			return runStatus(profileName, knockFirst)
		}),
	}
	cmd.Flags().BoolVar(&knockFirst, "knock", false, "knock first, then check the health port")
	return cmd
}

// runStatus authenticates the health service and reports the active grant.
// If knockFirst is true it sends a knock and waits briefly before checking.
func runStatus(profileName string, knockFirst bool) error {
	cfg, err := config.LoadClientConfig(clientConfigPath)
	if err != nil {
		return err
	}
	profile, err := config.GetProfile(cfg, profileName)
	if err != nil {
		return err
	}

	if knockFirst {
		fmt.Println("Knocking first...")
		if err := runKnock(profileName, "0.0.0.0"); err != nil {
			return fmt.Errorf("knock failed: %w", err)
		}
		// Give the firewall manager time to apply the rule before checking.
		fmt.Println("Waiting for firewall rule to propagate...")
		sleep(500 * time.Millisecond)
	}

	return printHealth(profile)
}

// ────────────────────────────────────────────────────────────────────────────
// openme add <name>
// ────────────────────────────────────────────────────────────────────────────

func newAddCmd() *cobra.Command {
	var (
		showQR       bool
		qrOutputPath string
		expires      string
		portsCSV     string
		profileName  string
	)

	cmd := &cobra.Command{
		Use:     "add <name>",
		GroupID: "server",
		Short:   "Register a new client and generate their config",
		Args:    cobra.ExactArgs(1),
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			return runAdd(args[0], showQR, qrOutputPath, expires, portsCSV, profileName)
		}),
	}

	cmd.Flags().BoolVar(&showQR, "qr", false, "display QR code in terminal")
	cmd.Flags().StringVar(&qrOutputPath, "qr-out", "", "write QR PNG to this file path")
	cmd.Flags().StringVar(&expires, "expires", "", "key expiry date (RFC3339, e.g. 2027-01-01T00:00:00Z)")
	cmd.Flags().StringVar(&portsCSV, "ports", "", "comma-separated port groups and specs, e.g. default,443/tcp,2000-2010/tcp (default: \"default\")")
	cmd.Flags().StringVar(&profileName, "profile", "", "profile name in the generated client config (default: server.default_profile or \"default\")")

	return cmd
}

func runAdd(name string, showQR bool, qrOut string, expires, portsCSV, profileName string) error {
	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		return fmt.Errorf("loading server config: %w", err)
	}

	if _, exists := cfg.Clients[name]; exists {
		return fmt.Errorf("client %q already exists; use 'openme revoke %s' first", name, name)
	}

	// Generate Ed25519 keypair for the new client.
	kp, err := internlcrypto.GenerateEd25519KeyPair()
	if err != nil {
		return fmt.Errorf("generating client keypair: %w", err)
	}

	// Parse --ports into []PortSpec.
	var portSpecs []config.PortSpec
	if portsCSV == "" {
		portSpecs = []config.PortSpec{"default"}
	} else {
		for _, part := range strings.Split(portsCSV, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				portSpecs = append(portSpecs, config.PortSpec(part))
			}
		}
	}

	// Validate: named groups must exist in cfg.Ports; inline specs must parse.
	for _, spec := range portSpecs {
		if _, err := config.ValidatePortSpec(spec, cfg.Ports); err != nil {
			return fmt.Errorf("invalid port spec %q: %w", spec, err)
		}
	}

	entry := &config.ClientEntry{
		Ed25519PubKey: internlcrypto.EncodeKey(kp.PublicKey),
		AllowedPorts:  portSpecs,
	}

	// Parse optional expiry.
	if expires != "" {
		t, err := time.Parse(time.RFC3339, expires)
		if err != nil {
			return fmt.Errorf("invalid expires date %q (use RFC3339): %w", expires, err)
		}
		entry.Expires = &t
	}

	cfg.Clients[name] = entry

	if err := config.SaveServerConfig(serverConfigPath, cfg); err != nil {
		return fmt.Errorf("saving server config: %w", err)
	}
	fmt.Printf("Client %q added to server config.\n\n", name)

	// Resolve profile name: --profile flag > server.default_profile > "default".
	if profileName == "" {
		profileName = cfg.Server.DefaultProfile
	}
	if profileName == "" {
		profileName = "default"
	}

	// Build and print client config.
	clientCfg := &config.ClientConfig{
		Profiles: map[string]*config.Profile{
			profileName: {
				ServerHost:         cfg.Server.Host,
				ServerUDPPort:      cfg.Server.UDPPort,
				ServerHealthPort:   cfg.Server.HealthPort,
				ServerHealthPubKey: cfg.Server.HealthPublicKey,
				ServerPubKey:       cfg.Server.PublicKey,
				PrivateKey:         internlcrypto.EncodeKey(kp.PrivateKey),
				PublicKey:          internlcrypto.EncodeKey(kp.PublicKey),
			},
		},
	}

	clientYAML, err := marshalYAML(clientCfg)
	if err != nil {
		return err
	}
	fmt.Printf("──── Client config for %s — profile %q (copy to ~/.openme/config.yaml) ────\n", name, profileName)
	fmt.Println(clientYAML)
	fmt.Println("────────────────────────────────────────────────────────────────")
	fmt.Printf("Key fingerprint: %s\n", internlcrypto.FingerprintKey(kp.PublicKey))

	// QR code.
	if showQR || qrOut != "" {
		payload := &qr.Payload{
			ProfileName:        profileName,
			ServerHost:         cfg.Server.Host,
			ServerUDPPort:      cfg.Server.UDPPort,
			ServerHealthPort:   cfg.Server.HealthPort,
			ServerHealthPubKey: cfg.Server.HealthPublicKey,
			ServerPubKey:       cfg.Server.PublicKey,
			ClientPrivKey:      internlcrypto.EncodeKey(kp.PrivateKey),
			ClientPubKey:       internlcrypto.EncodeKey(kp.PublicKey),
		}
		fmt.Println("\n⚠ WARNING: QR contains the client private key. Treat it as a secret!")
		if err := qr.Generate(payload, &qr.GenerateOptions{
			OutputPath: qrOut,
		}); err != nil {
			return fmt.Errorf("generating QR: %w", err)
		}
	}
	return nil
}

// ────────────────────────────────────────────────────────────────────────────
// openme list
// ────────────────────────────────────────────────────────────────────────────

func newListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		GroupID: "server",
		Short:   "List all registered clients",
		RunE:    withHelpHint(runList),
	}
}

func runList(cmd *cobra.Command, args []string) error {
	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		return err
	}
	if len(cfg.Clients) == 0 {
		fmt.Println("No clients registered.")
		return nil
	}
	fmt.Printf("%-20s %-18s %-30s %s\n", "NAME", "FINGERPRINT", "PORTS", "EXPIRES")
	fmt.Println("──────────────────────────────────────────────────────────────────────────")
	for name, entry := range cfg.Clients {
		fp := "invalid"
		if b, err := internlcrypto.DecodeKey(entry.Ed25519PubKey); err == nil {
			fp = internlcrypto.FingerprintKey(b)
		}
		exp := "never"
		if entry.Expires != nil {
			exp = entry.Expires.Format("2006-01-02")
		}
		ports := "default"
		if len(entry.AllowedPorts) > 0 {
			parts := make([]string, len(entry.AllowedPorts))
			for i, p := range entry.AllowedPorts {
				parts[i] = string(p)
			}
			ports = strings.Join(parts, ",")
		}
		fmt.Printf("%-20s %-18s %-30s %s\n", name, fp, ports, exp)
	}
	return nil
}

// ────────────────────────────────────────────────────────────────────────────
// openme revoke <name>
// ────────────────────────────────────────────────────────────────────────────

func newRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "revoke <name>",
		GroupID: "server",
		Short:   "Revoke a client's key (removes it from the server config)",
		Args:    cobra.ExactArgs(1),
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			return runRevoke(args[0])
		}),
	}
}

func runRevoke(name string) error {
	cfg, err := config.LoadServerConfig(serverConfigPath)
	if err != nil {
		return err
	}
	if _, ok := cfg.Clients[name]; !ok {
		return fmt.Errorf("client %q not found", name)
	}
	delete(cfg.Clients, name)
	if err := config.SaveServerConfig(serverConfigPath, cfg); err != nil {
		return err
	}
	fmt.Printf("Client %q revoked. Changes take effect immediately on next knock attempt.\n", name)
	return nil
}

// ────────────────────────────────────────────────────────────────────────────
// openme profiles [name]
// ────────────────────────────────────────────────────────────────────────────

func newProfilesCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "profiles [name]",
		GroupID: "client",
		Short:   "List client profiles",
		Long: `List all profiles in the client config file, or show details for a named profile.

Sensitive fields (private keys) are always redacted from the output.

Examples:
  openme profiles               # list all profiles
  openme profiles home          # show details for the 'home' profile`,
		Args: cobra.MaximumNArgs(1),
		RunE: withHelpHint(func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			return runProfiles(name)
		}),
	}
}

func runProfiles(name string) error {
	cfg, err := config.LoadClientConfig(clientConfigPath)
	if err != nil {
		return err
	}
	if len(cfg.Profiles) == 0 {
		fmt.Println("No profiles found.")
		return nil
	}

	// Show a single profile in detail.
	if name != "" {
		p, err := config.GetProfile(cfg, name)
		if err != nil {
			return err
		}
		printProfileDetail(name, p)
		return nil
	}

	// List all profiles.
	fmt.Printf("%-20s %-30s %-8s %s\n", "NAME", "SERVER", "PORT", "POST-KNOCK")
	fmt.Println("──────────────────────────────────────────────────────────────────")
	for n, p := range cfg.Profiles {
		postKnock := p.PostKnock
		if len(postKnock) > 24 {
			postKnock = postKnock[:21] + "..."
		}
		fmt.Printf("%-20s %-30s %-8d %s\n", n, p.ServerHost, p.ServerUDPPort, postKnock)
	}
	return nil
}

func printProfileDetail(name string, p *config.Profile) {
	pubKey := p.PublicKey
	if pubKey == "" {
		pubKey = "(none)"
	}
	serverPubKey := p.ServerPubKey
	if serverPubKey == "" {
		serverPubKey = "(none)"
	}
	postKnock := p.PostKnock
	if postKnock == "" {
		postKnock = "(none)"
	}
	fmt.Printf("Profile:       %s\n", name)
	fmt.Printf("Server:        %s\n", p.ServerHost)
	fmt.Printf("UDP port:      %d\n", p.ServerUDPPort)
	fmt.Printf("Server pubkey: %s\n", serverPubKey)
	fmt.Printf("Client pubkey: %s\n", pubKey)
	fmt.Printf("Private key:   (redacted)\n")
	fmt.Printf("Post-knock:    %s\n", postKnock)
}

// ────────────────────────────────────────────────────────────────────────────
// Helpers
// ────────────────────────────────────────────────────────────────────────────

// marshalYAML marshals v to a YAML string using the config package's yaml.Marshal.
func marshalYAML(v any) (string, error) {
	// We import yaml indirectly; use config's save path for simplicity.
	// For display purposes write to a temp file and read it back.
	f, err := os.CreateTemp("", "openme-*.yaml")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	f.Close()

	if err := config.SaveClientConfig(f.Name(), v.(*config.ClientConfig)); err != nil {
		return "", err
	}
	b, err := os.ReadFile(f.Name())
	return string(b), err
}
