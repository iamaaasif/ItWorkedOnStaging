VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all web panel agent deb package helpers test box docker cyberpanel e2e dev clean
all: web panel agent

web:
	cd web && npm ci && npm run build

panel:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/iwos-panel ./cmd/iwos-panel

agent:
	bash build-agent.sh '$(VERSION)'

# The Ubuntu packages, in dist/: make deb VERSION=1.0.0
deb: web
	bash build-deb.sh '$(VERSION)'

# Installs the package on clean Ubuntu 22.04 and 24.04, in Docker.
package:
	bash test/package.sh

test:
	go vet ./...
	go test -race ./...
	cd web && npm test

# Starts a real Ubuntu 24.04 with systemd in Docker and drives the panel and
# agent through it. Needs Docker and root.
e2e: panel agent helpers
	go test -tags e2e -count=1 -timeout 40m -v ./test/e2e

# The agent's own tests, inside a container. PATTERN picks some of them.
box: helpers
	bash test/box.sh '$(PATTERN)'

# Docker apps, with a real Docker inside a container.
docker:
	bash test/docker.sh '$(PATTERN)'

# The agent against CyberPanel's own code. Needs Docker and GitHub.
cyberpanel: panel agent
	bash test/cyberpanel.sh

helpers:
	cd test/helpers && CGO_ENABLED=0 go build -o ../../bin/helpers .

dev: agent
	IWOS_ALLOW=127.0.0.1 IWOS_AGENT_HOST=127.0.0.1 go run ./cmd/iwos-panel & cd web && npm run dev

clean:
	rm -rf bin dist
