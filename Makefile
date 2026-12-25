GO ?= go
CC ?= gcc
CARGO ?= cargo
CFLAGS ?= -std=c11 -Wall -Wextra -Werror -O2
PREFIX ?= /usr/local

.PHONY: all test-agent fuzz-agent build build-control-plane build-worker build-cli install-cli test clean run-control-plane install install-control-plane install-worker

all: build

build: build-control-plane build-worker build-cli

build-control-plane: bin/forge-control-plane

build-cli: bin/forge

build-worker: bin/forge-exporter bin/forge-agent bin/forge-launcher

bin:
	mkdir -p bin

bin/forge-control-plane: go.mod control-plane/cmd/forge-control-plane/main.go $(shell find control-plane -name '*.go')
	mkdir -p bin
	$(GO) build -trimpath -o $@ ./control-plane/cmd/forge-control-plane

bin/forge: go.mod $(wildcard cmd/forge/*.go)
	mkdir -p bin
	$(GO) build -trimpath -o $@ ./cmd/forge

bin/forge-exporter: go.mod cmd/forge-exporter/main.go
	mkdir -p bin
	$(GO) build -trimpath -o $@ ./cmd/forge-exporter

bin/forge-agent: agent/src/forge_agent.c agent/src/json_parser.c agent/src/json_parser.h
	mkdir -p bin
	$(CC) $(CFLAGS) -pthread -o $@ $< agent/src/json_parser.c

bin/forge-launcher: launcher/Cargo.toml launcher/Cargo.lock $(wildcard launcher/src/*.rs)
	mkdir -p bin
	$(CARGO) build --release --locked --manifest-path launcher/Cargo.toml
	install -m 0755 launcher/target/release/forge-launcher $@

test-agent:
	mkdir -p bin
	$(CC) $(CFLAGS) -fsanitize=address,undefined -fno-sanitize-recover=undefined -o bin/json-test tests/agent/json_test.c agent/src/json_parser.c
	./bin/json-test

# Needs clang. New inputs stay in bin/, only tests/agent/corpus is committed.
FUZZ_SECONDS ?= 60
fuzz-agent:
	for target in task response; do \
		mkdir -p bin/corpus-$$target && \
		clang -std=c11 -g -O1 -pthread -fsanitize=fuzzer,address,undefined -fno-sanitize-recover=undefined -o bin/fuzz-$$target tests/agent/fuzz_$$target.c agent/src/json_parser.c && \
		./bin/fuzz-$$target -max_total_time=$(FUZZ_SECONDS) -max_len=4096 -dict=tests/agent/json.dict -artifact_prefix=bin/ bin/corpus-$$target tests/agent/corpus/$$target || exit 1; \
	done

test: build test-agent
	$(GO) test ./...
	$(CARGO) test --locked --manifest-path launcher/Cargo.toml

run-control-plane: bin/forge-control-plane
	./bin/forge-control-plane

install: install-control-plane install-worker

install-control-plane: build-control-plane
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 bin/forge-control-plane $(DESTDIR)$(PREFIX)/bin/forge-control-plane

install-cli: build-cli
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 bin/forge $(DESTDIR)$(PREFIX)/bin/forge

install-worker: build-worker
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 bin/forge-exporter $(DESTDIR)$(PREFIX)/bin/forge-exporter
	install -m 0755 bin/forge-agent $(DESTDIR)$(PREFIX)/bin/forge-agent
	install -m 0755 bin/forge-launcher $(DESTDIR)$(PREFIX)/bin/forge-launcher

clean:
	rm -rf bin data launcher/target
