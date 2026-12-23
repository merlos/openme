# openme

[![CLI](https://github.com/merlos/openme/actions/workflows/dev-cli.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-cli.yml)
[![C library](https://github.com/merlos/openme/actions/workflows/dev-openmelib.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-openmelib.yml)
[![Apple library](https://github.com/merlos/openme/actions/workflows/dev-apple-openmekit.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-apple-openmekit.yml)
[![Apple apps](https://github.com/merlos/openme/actions/workflows/dev-apple-apps.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-apple-apps.yml)
[![Android](https://github.com/merlos/openme/actions/workflows/dev-android.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-android.yml)
[![Windows](https://github.com/merlos/openme/actions/workflows/dev-windows.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/dev-windows.yml)
[![Documentation](https://github.com/merlos/openme/actions/workflows/docs.yml/badge.svg)](https://github.com/merlos/openme/actions/workflows/docs.yml)
[![Latest release](https://img.shields.io/github/v/release/merlos/openme)](https://github.com/merlos/openme/releases)
[![License](https://img.shields.io/github/license/merlos/openme)](LICENSE)

> Open your firewall with a single encrypted packet. Nothing else is ever visible.

openme is a **Single Packet Authentication (SPA)** tool. To a port scanner, every port is always closed. Only clients holding a valid Ed25519 key can send a knock that temporarily opens a firewall rule — and the knock itself looks like random noise on the wire.

```
Client                              Server (port always CLOSED to scanners)
  │                                     │
  │──── 165 bytes of encrypted UDP ────>│  verify signature
  │                                     │  decrypt payload
  │                                     │  open firewall rule for 30s
  │<══════════ SSH / HTTPS / etc. ══════│
```


## Getting Started with the CLI

### Install

```bash
# Build from source (requires Go 1.21+)
git clone https://github.com/merlos/openme
cd openme/cli
go mod download
go build -o openme ./cmd/openme
sudo mv openme /usr/local/bin/
```

Pre-built binaries for Linux, macOS and Windows are available on the [Releases](https://github.com/merlos/openme/releases) page.

### Server setup

```bash
# 1. Initialise — generates keys and writes /etc/openme/config.yaml
sudo openme init --server myserver.example.com

# 2. Register a client
sudo openme add alice

# 3. Start the server
sudo openme serve
```

`openme add alice` prints a ready-to-use client config block and an optional QR code. Copy it to `~/.openme/config.yaml` on the client machine.

### Client usage

```bash
# Check the server is reachable
openme status

# Send a knock (opens firewall for your source IP)
openme knock

# Knock a named profile, then SSH automatically
openme knock home

# Knock to open for a specific IP instead of your source IP
openme knock --ip 10.0.0.5
```

See [cli/README.md](cli/README.md) for the full CLI reference, configuration options, and cross-compilation instructions.

---

## Documentation

The full documentation is published at **[openme.merlos.org/docs](https://openme.merlos.org/docs)**.

| Section | Description |
|---------|-------------|
| [Getting Started](https://openme.merlos.org/docs/getting-started/) | Step-by-step server and client setup |
| [Configuration](https://openme.merlos.org/docs/configuration/) | All config options for server and client |
| [FAQ](https://openme.merlos.org/docs/faq/) | Common questions |
| [Protocol](https://openme.merlos.org/docs/protocol/) | Wire format, cryptographic design, security properties |
| [Security Model](https://openme.merlos.org/docs/security/) | Threat model, what is and isn't protected |

| [For Developers](https://openme.merlos.org/docs/developer/) | Documentation For developers |

To build and preview the docs locally:

```bash
# 1. Populate _variables.yml with real release versions (requires: gh auth login)
./docs/scripts/gen-variables.sh

# 2. Or skip GitHub auth / network access entirely (uses "0.0.1-dev" as version)
./docs/scripts/gen-variables.sh --offline

# 3. Preview with live reload
cd docs && quarto preview

# 4. Full static render
cd docs && quarto render
```

`docs/scripts/gen-variables.sh` is also called automatically by the
`.github/workflows/docs.yml` CI workflow on every tagged release.

---

## Platform Status

| Platform | Status | Notes |
|----------|--------|-------|
| Linux (CLI + server) | ✅ Active | iptables & nftables |
| macOS (CLI client) | ✅ Active | Cross-compiled from Go |
| Windows (CLI client) | ✅ Active | Cross-compiled from Go |
| Windows GUI | ✅ Active | WPF system-tray app (.NET 8) |
| macOS GUI | ✅ Active | SwiftUI menu bar app |
| Android | ✅ Active | Jetpack Compose app |
| iOS | ✅ Active | SwiftUI app (iPhone/iPad) |

---

---

## Repository Layout

```
openme/
├── cli/          Go server daemon + cross-platform CLI
├── apple/
│   ├── OpenMeKit/      Swift package — shared SPA client library (iOS, macOS, watchOS)
│   ├── openme-ios/     iOS app (SwiftUI, Profiles, QR/YAML import, knock widget)
│   ├── openme-macos/   macOS app (SwiftUI menu-bar, Profiles, AppleScript post-knock)
│   ├── openme-watch/   watchOS app (WatchConnectivity sync from iPhone)
│   ├── openme-widget/  iOS/macOS WidgetKit widget (one-tap knock from home screen)
│   └── openme.xcworkspace/
├── android/
│   ├── openmekit/      Kotlin library — SPA protocol, profile storage, YAML/QR import
│   └── app/            Android app (Jetpack Compose, Material 3)
├── windows/
│   ├── OpenMeKit/      .NET client library (Kotlin-equivalent)
│   ├── openme-windows/ WPF system-tray application
│   └── OpenMeKit.Tests/
├── c/
│   └── openmelib/  Pure C99 SPA client library (ESP32, Arduino, Linux, macOS, Windows)
├── docs/         Quarto documentation site   → openme.merlos.org/docs/
└── website/      Marketing landing page      → openme.merlos.org
```

---


## Contributing

Each platform has its own subdirectory, build toolchain and README. Start with the directory most relevant to what you want to work on. All cryptographic protocol changes should be discussed in an issue first.

## License

MIT — see [LICENSE](LICENSE).
