VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all web panel agent test e2e dev clean
all: web panel agent

web:
	cd web && npm ci && npm run build

panel:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/iwos-panel ./cmd/iwos-panel

agent:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/iwos-agent-linux-amd64 ./cmd/iwos-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/iwos-agent-linux-arm64 ./cmd/iwos-agent

test:
	go vet ./...
	go test -race ./...

# Starts a real Ubuntu 24.04 with systemd in Docker and drives the panel and
# agent through it. Needs Docker and root.
e2e: panel agent
	go test -tags e2e -count=1 -v ./test/e2e

dev: agent
	IWOS_AGENT_HOST=127.0.0.1 go run ./cmd/iwos-panel & cd web && npm run dev

clean:
	rm -rf bin
