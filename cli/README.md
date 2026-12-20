# openme - CLI

> Single Packet Authentication (SPA) — open your firewall with one encrypted packet.

This CLI has the server and a client in one single binary.


`openme` lets authenticated clients send a single encrypted UDP packet to temporarily open a firewall port. To a port scanner the port is always closed. Only clients holding a valid Ed25519 key can knock.

**→ Full documentation at [openme.merlos.org/docs](https://openme.merlos.org/docs)**

---

## Quick Start

```bash
# Init server configuration
sudo openme init --server myserver.example.com

# Add a client, it displays the contents that need to be added to the client.
sudo openme add alice
# for mobile clients you can scan the qr code.
sudo openme add alice --qr

sudo openme serve

# Monitor who is currently allowed in (and last-seen history)
sudo openme sessions

# Client
openme knock
```

See the [Getting Started guide](https://openme.merlos.org/docs/getting-started/) for a full walkthrough.

---

## Installation

### Debian / Ubuntu / Raspbian

Download the `.deb` for your architecture from the [Releases](https://github.com/merlos/openme/releases) page, then:

```bash
# amd64 (x86-64 servers/desktops)
sudo dpkg -i openme_<version>_amd64.deb

# arm64 (Raspberry Pi 5, 64-bit arm servers …)
sudo dpkg -i openme_<version>_arm64.deb
```

The package installs the binary at `/usr/bin/openme`, drops a systemd unit at
`/lib/systemd/system/openme.service`, and enables it automatically via the
`postinst` script.  Initialise the server before starting:

```bash
sudo openme init --server myserver.example.com
sudo openme add alice
sudo systemctl start openme
```

To build the `.deb` packages yourself (requires `dpkg-dev`):

```bash
cd cli
make package-deb          # builds both amd64 and arm64 into dist/
# or individually:
make package-deb-amd64
make package-deb-arm64
```

---

### Arch Linux

A `PKGBUILD` is provided in [`packaging/arch/`](packaging/arch/):

```bash
git clone https://github.com/merlos/openme
cd openme/cli/packaging/arch
makepkg -si
```

This builds from source (requires `go`), installs the binary and the
systemd unit, then enables the service.

---

## Build from Source

Requires **Go 1.21+**.

```bash
git clone https://github.com/merlos/openme
cd openme/cli
make build         
sudo mv openme /usr/local/bin/
```
To build for all compatible architectures 
```bash
make build-all 
```

Which leaves the binaries in `./dist/openme-<os>-<arch>`, such as `openme-darwing-arm64`, `openme-linux-amd64`.

If you prefer a raw `go build`, embed the version with LDFLAGS:

```bash
go build -o openme ./cmd/openme
```
Setting the version: 

```bash
VERSION=1.2.3
go build -ldflags="-s -w -X github.com/merlos/openme/cli/pkg/version.Version=${VERSION}" -o openme ./cmd/openme
```

### Release Builds

These targets always derive the embedded version from the most recent
`cli-v*` git tag. If no matching tag exists, version falls back to
`0.0.0-dev`.

```bash
# Build current platform release binary (openme)
make build-release

# Build all release binaries into dist/
make build-all-release

# alternatively forcing the version
make build VERSION=1.2.4
make build-all VERSION=1.2.4
```

### Cross-Compilation

```bash
GOOS=linux   GOARCH=amd64 go build -o openme-linux-amd64        ./cmd/openme
GOOS=linux   GOARCH=arm64 go build -o openme-linux-arm64         ./cmd/openme
GOOS=darwin  GOARCH=arm64 go build -o openme-darwin-arm64        ./cmd/openme
GOOS=windows GOARCH=amd64 go build -o openme-windows-amd64.exe   ./cmd/openme
```

Pre-built binaries are available on the [Releases](https://github.com/merlos/openme/releases) page.\
Full notes: [openme.merlos.org/docs/getting-started/cross-compilation](https://openme.merlos.org/docs/getting-started/cross-compilation)

---

## Documentation

| Topic | Link |
|-------|------|
| Getting Started | [openme.merlos.org/docs/getting-started](https://openme.merlos.org/docs/getting-started/) |
| Server Setup | [openme.merlos.org/docs/getting-started/server-setup](https://openme.merlos.org/docs/getting-started/server-setup) |
| Client Setup | [openme.merlos.org/docs/getting-started/client-setup](https://openme.merlos.org/docs/getting-started/client-setup) |
| Adding Clients | [openme.merlos.org/docs/getting-started/adding-clients](https://openme.merlos.org/docs/getting-started/adding-clients) |
| Configuration — Server | [openme.merlos.org/docs/configuration/server](https://openme.merlos.org/docs/configuration/server) |
| Configuration — Client | [openme.merlos.org/docs/configuration/client](https://openme.merlos.org/docs/configuration/client) |
| Firewall Backends | [openme.merlos.org/docs/configuration/firewall](https://openme.merlos.org/docs/configuration/firewall) |
| Monitoring Sessions | [openme.merlos.org/docs/getting-started/server-setup#sessions](https://openme.merlos.org/docs/getting-started/server-setup.html#sessions) |
| Protocol | [openme.merlos.org/docs/protocol](https://openme.merlos.org/docs/protocol/) |
| Security Model | [openme.merlos.org/docs/security](https://openme.merlos.org/docs/security/) |
| FAQ | [openme.merlos.org/docs/faq](https://openme.merlos.org/docs/faq/) |

---

## Development

```bash
# Run all tests
go test ./...

# Run with race detector
go test -race ./...

# Generate coverage report
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out

# Vet
go vet ./...
```

Firewall command tests run on Linux, macOS, and Windows without changing the
host firewall. The shared `testdata/commandstub` helper copies the test
executable to a temporary directory as fake `iptables`, `ip6tables`, `nft`, and
`sh` commands. It records their arguments and can simulate command failures;
it does not execute firewall commands or shell scripts. Tests using the helper
must call its dispatcher from `TestMain` and must not run in parallel because
the helper temporarily changes `PATH` and other environment variables.

---

## License

MIT — see [LICENSE](../LICENSE).
