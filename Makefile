VERSION ?= 0.1.0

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

install: # run "make" first, so nothing is compiled as root
	./install.sh

uninstall:
	./uninstall.sh

.PHONY: build check race bench install uninstall
