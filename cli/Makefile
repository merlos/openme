BINARY   = openme
DIST     = dist
MODULE   = github.com/merlos/openme

# Non-release builds always use the development version.
# Release targets set VERSION from the most recent cli-v* tag.
VERSION  ?= 0.0.0-dev

# ReleaseVersion is always derived from the latest cli-v* tag (fallback: 0.0.0-dev).
ReleaseVersion = $(shell git describe --tags --abbrev=0 --match 'cli-v*' 2>/dev/null | sed 's/^cli-v//' || echo "0.0.0-dev")

DEB_STAGING = $(DIST)/.deb-staging

# GO_LDFLAGS used when building to inject build-time variables (e.g. Version).
# Use a distinct variable name to avoid collision with environment LDFLAGS.
GO_LDFLAGS ?= -s -w -X github.com/merlos/openme/cli/pkg/version.Version=$(VERSION)

TARGETS = \
	linux/amd64 \
	linux/arm64 \
	linux/arm \
	linux/386 \
	linux/riscv64 \
	darwin/amd64 \
	darwin/arm64 \
	windows/amd64 \
	windows/arm64 \
	freebsd/amd64

.PHONY: all build build-release test lint clean docs build-all build-all-release release \
        package-deb package-deb-amd64 package-deb-arm64 man

all: build

## Build for the current platform
build:
	go build -ldflags="$(GO_LDFLAGS)" -o $(BINARY) ./cmd/openme

## Build for the current platform using tag-derived release version (fallback: 0.0.0-dev)
build-release:
	@$(MAKE) build VERSION="$(ReleaseVersion)"

## Run all tests with race detector and coverage
test:
	go test -race -coverprofile=coverage.out ./...
	@echo ""
	@go tool cover -func=coverage.out | tail -1
	@coverage=$$(go tool cover -func=coverage.out | awk '/^total:/ {gsub(/%/, "", $$3); print $$3}'); \
		echo "Statement coverage: $$coverage%"; \
		awk -v coverage="$$coverage" 'BEGIN { if (coverage + 0 < 95) { print "Coverage gate failed: coverage must be at least 95%, got " coverage "%"; exit 1 } }'

## Run go vet and staticcheck
lint:
	go vet ./...
	@which staticcheck >/dev/null 2>&1 && staticcheck ./... || echo "staticcheck not installed — run: go install honnef.co/go/tools/cmd/staticcheck@latest"

## Cross-compile for all platforms
build-all: $(TARGETS)

$(TARGETS):
	$(eval GOOS   := $(word 1,$(subst /, ,$@)))
	$(eval GOARCH := $(word 2,$(subst /, ,$@)))
	$(eval GOARM  := $(if $(filter arm,$(GOARCH)),7,))
	$(eval EXT    := $(if $(filter windows,$(GOOS)),.exe,))
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) GOARM=$(GOARM) \
		go build -ldflags="$(GO_LDFLAGS)" \
		-o $(DIST)/$(BINARY)-$(GOOS)-$(GOARCH)$(EXT) \
		./cmd/openme
	@echo "Built $(DIST)/$(BINARY)-$(GOOS)-$(GOARCH)$(EXT)"

## Cross-compile for all release platforms using tag-derived release version (fallback: 0.0.0-dev)
build-all-release:
	@$(MAKE) build-all VERSION="$(ReleaseVersion)"

## Generate API docs using pkgsite (requires: go install golang.org/x/pkgsite/cmd/pkgsite@latest)
docs:
	@which pkgsite >/dev/null 2>&1 || (echo "Install pkgsite: go install golang.org/x/pkgsite/cmd/pkgsite@latest" && exit 1)
	pkgsite -open .

## Build release archives with checksums
release: build-all-release
	@cd $(DIST) && sha256sum $(BINARY)-* > sha256sums.txt
	@echo "Release artifacts in $(DIST)/"
	@ls -lh $(DIST)/

## Build and gzip the man page
man:
	gzip -k -9 -f packaging/openme.1
	cp packaging/openme.1.gz $(DIST)/openme.1.gz
	@echo "Man page: $(DIST)/openme.1.gz"

## Remove build artifacts
clean:
	rm -rf $(DIST) $(BINARY) coverage.out packaging/openme.1.gz

# ─── Packaging ────────────────────────────────────────────────────────────────

## Build .deb packages for both amd64 and arm64 (requires dpkg-dev)
package-deb: package-deb-amd64 package-deb-arm64

# Target-specific variables select the right arch for each .deb.
package-deb-amd64: _GOARCH  = amd64
package-deb-amd64: _DEBARCH = amd64
package-deb-arm64: _GOARCH  = arm64
package-deb-arm64: _DEBARCH = arm64

## Build a single .deb for the given arch (called via package-deb-amd64 / package-deb-arm64)
package-deb-amd64 package-deb-arm64:
	@echo "→ Building $(BINARY) $(VERSION) .deb for $(_DEBARCH) …"
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(_GOARCH) \
		go build -ldflags="$(GO_LDFLAGS)" \
		-o $(DIST)/$(BINARY)-linux-$(_GOARCH) \
		./cmd/openme

	@rm -rf  $(DEB_STAGING)
	@mkdir -p $(DEB_STAGING)/DEBIAN \
	           $(DEB_STAGING)/usr/bin \
	           $(DEB_STAGING)/usr/share/man/man1 \
	           $(DEB_STAGING)/lib/systemd/system \
	           $(DEB_STAGING)/etc/openme

	# Instantiate the control template
	sed 's/{{VERSION}}/$(VERSION)/; s/{{ARCH}}/$(_DEBARCH)/' \
		packaging/debian/control > $(DEB_STAGING)/DEBIAN/control

	install -m 0755 packaging/debian/postinst   $(DEB_STAGING)/DEBIAN/postinst
	install -m 0755 packaging/debian/prerm       $(DEB_STAGING)/DEBIAN/prerm
	install -m 0644 packaging/debian/conffiles   $(DEB_STAGING)/DEBIAN/conffiles

	install -m 0755 $(DIST)/$(BINARY)-linux-$(_GOARCH) \
	                $(DEB_STAGING)/usr/bin/$(BINARY)
	gzip -k -9 -f packaging/openme.1
	install -m 0644 packaging/openme.1.gz \
	                $(DEB_STAGING)/usr/share/man/man1/openme.1.gz
	install -m 0644 packaging/systemd/openme.service \
	                $(DEB_STAGING)/lib/systemd/system/openme.service

	dpkg-deb --root-owner-group --build \
		$(DEB_STAGING) \
		$(DIST)/$(BINARY)_$(VERSION)_$(_DEBARCH).deb
	@echo "Created $(DIST)/$(BINARY)_$(VERSION)_$(_DEBARCH).deb"
