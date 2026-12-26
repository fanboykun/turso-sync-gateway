VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)"
CMD     := ./cmd/turso-sync-gateway

.PHONY: build test e2e release clean

build:
	$(GOBUILD) -o bin/ $(CMD)

test:
	go vet ./...
	go test -race ./...

# Needs a tursodb binary: make e2e TURSODB=/path/to/tursodb
e2e:
	@test -n "$(TURSODB)" || { echo "set TURSODB=/path/to/tursodb"; exit 1; }
	cd e2e && TURSODB="$(abspath $(TURSODB))" go test -count=1 ./...

release: clean
	@mkdir -p dist
	@set -e; for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "building $$t"; \
		GOOS=$$os GOARCH=$$arch $(GOBUILD) -o dist/turso-sync-gateway-$$os-$$arch$$ext $(CMD); \
	done
	@cd dist && sha256sum turso-sync-gateway-* > SHA256SUMS

clean:
	rm -rf bin dist
