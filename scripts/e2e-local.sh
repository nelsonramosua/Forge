#!/usr/bin/env bash
# Builds Forge and deploys a sample app with the real binaries and units inside a disposable container. Needs Docker, cgroup v2 and Linux 6.5 or newer.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

make -C "${ROOT_DIR}" build >/dev/null
"${ROOT_DIR}/tests/container/run.sh" e2e.py
