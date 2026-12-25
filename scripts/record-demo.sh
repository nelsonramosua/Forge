#!/usr/bin/env bash
# Records docs/demo.gif from a real run in a disposable container. Needs Docker and the binaries from `make build`.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE="ghcr.io/asciinema/agg:1.5.0"
NAME="forge-demo-$$"
CAST="$(mktemp)"

cleanup() {
  docker rm -f "${NAME}" >/dev/null 2>&1 || true
  rm -f "${CAST}"
}
trap cleanup EXIT

"${ROOT_DIR}/tests/container/run.sh" demo.py >"${CAST}"
docker create --name "${NAME}" "${IMAGE}" --theme github-dark --font-size 16 --last-frame-duration 5 /demo.cast /demo.gif >/dev/null
docker cp -q "${CAST}" "${NAME}:/demo.cast"
docker start -a "${NAME}" >/dev/null 2>&1
docker cp -q "${NAME}:/demo.gif" "${ROOT_DIR}/docs/demo.gif"
