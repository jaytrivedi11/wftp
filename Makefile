.PHONY: install build test vet clean signal-linux desktop desktop-test
BIN := bin
VERSION ?= dev
LDFLAGS := -X main.version=$(VERSION)

# Puts `wftp` in your Go bin folder, so it works from anywhere.
install:
	go install -ldflags "$(LDFLAGS)" ./cmd/wftp

build:
	go build -o $(BIN)/wftp-signal ./cmd/wftp-signal
	go build -ldflags "$(LDFLAGS)" -o $(BIN)/wftp ./cmd/wftp

test:
	go test -race ./...

vet:
	go vet ./...

clean:
	rm -rf $(BIN)

# Cross-compile the signaling server for a Linux VPS (output: bin/linux/wftp-signal).
signal-linux:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BIN)/linux/wftp-signal ./cmd/wftp-signal

# Desktop app (Tauri). Needs the `wftp` binary from `make build`.
desktop:
	cd desktop/src-tauri && cargo build --release

desktop-test: build
	cd desktop/src-tauri && cargo test -- --ignored
