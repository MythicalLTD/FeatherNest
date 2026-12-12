GIT_HEAD = $(shell git rev-parse HEAD 2>/dev/null | head -c8)
VERSION ?= $(if $(GIT_HEAD),dev-$(GIT_HEAD),develop)
LDFLAGS = -s -w -X github.com/mythicalltd/feathernest/internal/system.Version=$(VERSION)

.PHONY: build test integration lint clean install deb deb-dev

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o build/feathernest_linux_amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o build/feathernest_linux_arm64 .

test:
	go test -race ./...

# Needs a running Docker daemon and root (loop mounts). Pulls real images.
integration:
	go test -tags integration -count=1 -timeout 30m -v ./internal/manager/

lint:
	gofmt -l . | (! grep .)
	go vet ./...

install: build
	install -m 0755 build/feathernest_linux_$(shell go env GOARCH) /usr/local/bin/feathernest
	install -m 0644 packaging/feathernest.service /etc/systemd/system/feathernest.service
	install -d -m 0700 /etc/feathernest

# Debian packages for both channels; see scripts/build-deb.sh.
deb:
	PACKAGE_CHANNEL=prod ./scripts/build-deb.sh

deb-dev:
	PACKAGE_CHANNEL=dev ./scripts/build-deb.sh

clean:
	rm -rf build/ dist/
