BINARY := bin/aero-android
VERSION ?= 0.2.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build build-u2 test test-race cross-build clean

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/aero-android

build-u2:
	./tools/aero-u2-agent/build.sh

test:
	go test ./...

test-race:
	go test -race -count=1 ./...

cross-build:
	@mkdir -p dist
	@for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do \
		GOOS=$${target%/*}; GOARCH=$${target#*/}; EXT=""; \
		if [ "$$GOOS" = "windows" ]; then EXT=".exe"; fi; \
		echo "Building $$GOOS/$$GOARCH..."; \
		CGO_ENABLED=0 GOOS="$$GOOS" GOARCH="$$GOARCH" go build -trimpath -ldflags "$(LDFLAGS)" -o "dist/aero-android-$$GOOS-$$GOARCH$$EXT" ./cmd/aero-android; \
	done

clean:
	rm -rf bin dist
