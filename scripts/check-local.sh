#!/usr/bin/env bash
set -euo pipefail

make clean
make build
make test
go test -race ./...
go vet ./...
cargo clippy --locked --manifest-path launcher/Cargo.toml --all-targets -- -D warnings
