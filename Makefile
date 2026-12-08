VERSION ?= 0.1.2
KEY ?= $(HOME)/.config/optid/release.pem

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o optid .

check:
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test ./...
	go build ./...

race:
	go test -race ./...

bench:
	go test -run '^$$' -bench . ./internal/metrics

# Commit and push dist/ to publish; installed systems then update themselves.
# shortcut: each release adds about 2 MB to git history, use GitHub Releases if that hurts.
release: check build
	mkdir -p dist
	tar -czf dist/optid.tar.gz --owner=0 --group=0 optid README.md LICENSE config.json get.sh install.sh uninstall.sh contrib
	echo "$(VERSION) $$(sha256sum dist/optid.tar.gz | cut -d' ' -f1)" >dist/manifest
	openssl pkeyutl -sign -inkey $(KEY) -rawin -in dist/manifest -out dist/manifest.sig

install: # run "make" first, so nothing is compiled as root
	./install.sh

uninstall:
	./uninstall.sh

.PHONY: build check race bench release install uninstall
