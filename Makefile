BINARY := oracle_quarter_patch_downloader
VERSION := $(shell git describe --tags --abbrev=0 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)
DIST_PLATFORMS := linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64
DIST_FILES := config.json.template patches.csv.template README.md LICENSE

.PHONY: build vet test cross clean dist

build:
	go build -ldflags "$(LDFLAGS)" ./...

vet:
	go vet ./...

test:
	go test ./...

# Cross-compile smoke check (no release artifacts, binaries discarded).
# CGO_ENABLED=0 keeps the binaries pure static.
cross:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./...

# Version-stamped release archives under build/ (replaces the legacy
# build.sh zip flow): one archive per platform holding the binary plus
# the templates/README/LICENSE, with a sha256sums.txt alongside.
# VERSION defaults to the latest git tag; override for test builds:
#   make dist VERSION=test
dist: clean-dist
	mkdir -p build/dist
	set -e; \
	for plat in $(DIST_PLATFORMS); do \
		os=$${plat%/*}; arch=$${plat#*/}; \
		suffix=""; archive_ext="tar.gz"; \
		if [ "$$os" = "windows" ]; then suffix=".exe"; archive_ext="zip"; fi; \
		name="$(BINARY)_$(VERSION)_$${os}_$${arch}"; \
		staging="build/dist/staging-$$name"; \
		mkdir -p "$$staging"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 \
			go build -ldflags "$(LDFLAGS)" \
			-o "$$staging/$(BINARY)$$suffix" ./cmd/oracle_quarter_patch_downloader; \
		cp $(DIST_FILES) "$$staging/"; \
		if [ "$$archive_ext" = "zip" ]; then \
			(cd "$$staging" && zip -q "../$$name.zip" $(BINARY)$$suffix $(DIST_FILES)); \
		else \
			tar -czf "build/dist/$$name.tar.gz" -C "$$staging" $(BINARY) $(DIST_FILES); \
		fi; \
	done
	rm -rf build/dist/staging-*
	(cd build/dist && sha256sum * > sha256sums.txt)
	ls build/dist

clean-dist:
	rm -rf build/dist

clean:
	go clean ./...
	rm -f $(BINARY)