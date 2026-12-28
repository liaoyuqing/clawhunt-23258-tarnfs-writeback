SHELL := /bin/sh
GO ?= go
export GOTOOLCHAIN := local

.PHONY: build vet test bench fmt clean

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

test:
	$(GO) test ./... -count=1

bench:
	$(GO) run ./cmd/tarnbench -image bench-tarnfs.img -json bench-current.json

fmt:
	gofmt -l internal cmd tarnfs.go

clean:
	rm -f bench-tarnfs.img bench-current.json
