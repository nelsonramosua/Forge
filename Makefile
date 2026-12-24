GO ?= go
CC ?= gcc
CARGO ?= cargo
CFLAGS ?= -std=c11 -Wall -Wextra -Werror -O2
PREFIX ?= /usr/local

.PHONY: all build build-control-plane build-worker test clean run-control-plane install install-control-plane install-worker

all: build

build: build-control-plane build-worker

build-control-plane: bin/forge-control-plane

build-worker: bin/forge-exporter bin/forge-agent bin/forge-build-runner bin/forge-launcher

bin:
	mkdir -p bin

bin/forge-control-plane: go.mod control-plane/cmd/forge-control-plane/main.go $(shell find control-plane -name '*.go')
	mkdir -p bin
	$(GO) build -o $@ ./control-plane/cmd/forge-control-plane

bin/forge-exporter: go.mod cmd/forge-exporter/main.go
	mkdir -p bin
	$(GO) build -o $@ ./cmd/forge-exporter

bin/forge-agent: agent/src/forge_agent.c agent/src/json_parser.c agent/src/json_parser.h
	mkdir -p bin
	$(CC) $(CFLAGS) -pthread -o $@ $< agent/src/json_parser.c

bin/forge-build-runner: build-runner/src/forge_build_runner.c
	mkdir -p bin
	$(CC) $(CFLAGS) -o $@ $<

bin/forge-launcher: launcher/Cargo.toml launcher/Cargo.lock $(wildcard launcher/src/*.rs)
	mkdir -p bin
	$(CARGO) build --release --locked --manifest-path launcher/Cargo.toml
	install -m 0755 launcher/target/release/forge-launcher $@

test: build
	$(GO) test ./...
	$(CARGO) test --locked --manifest-path launcher/Cargo.toml

run-control-plane: bin/forge-control-plane
	./bin/forge-control-plane

install: install-control-plane install-worker

install-control-plane: build-control-plane
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 bin/forge-control-plane $(DESTDIR)$(PREFIX)/bin/forge-control-plane

install-worker: build-worker
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 bin/forge-exporter $(DESTDIR)$(PREFIX)/bin/forge-exporter
	install -m 0755 bin/forge-agent $(DESTDIR)$(PREFIX)/bin/forge-agent
	install -m 0755 bin/forge-build-runner $(DESTDIR)$(PREFIX)/bin/forge-build-runner
	install -m 0755 bin/forge-launcher $(DESTDIR)$(PREFIX)/bin/forge-launcher

clean:
	rm -rf bin data launcher/target
