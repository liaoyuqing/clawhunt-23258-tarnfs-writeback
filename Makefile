SHELL := /bin/sh
GO ?= go
export PATH := /usr/local/go/bin:$(PATH)
export GOTOOLCHAIN := local

ARM ?= starter
CAND ?=

ifeq ($(ARM),candidate)
EVAL_ARGS := -repo "$(CURDIR)" -arm candidate -cand "$(CAND)"
else
EVAL_ARGS := -repo "$(CURDIR)" -arm "$(ARM)"
endif

.PHONY: build test bench eval fmt clean

build:
	cd environment && $(GO) build ./...

test:
	cd environment && $(GO) vet ./... && $(GO) test ./... -count=1

bench:
	cd environment && $(GO) run ./cmd/tarnbench -image bench-tarnfs.img -json bench-current.json && rm -f bench-tarnfs.img

# ARM=starter: contract passes, performance gates fail (exit 1).
# ARM=reference: full reference solution, exit 0 when every gate passes.
# ARM=candidate CAND=<patch>: candidate patch against the starter.
eval:
	cd tools/eval && $(GO) run . $(EVAL_ARGS)

fmt:
	cd environment && gofmt -l internal cmd tarnfs.go

clean:
	rm -f environment/bench-tarnfs.img environment/bench-current.json
