#!/usr/bin/env bash
# Runs a test script inside a disposable privileged container with the real systemd units. Usage: run.sh SCRIPT [ARGS...]
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IMAGE="forge-test-worker:22.04"
NAME="forge-test-$$"
STAGE="$(mktemp -d)"

cleanup() {
  docker rm -f "${NAME}" "${NAME}-peer" >/dev/null 2>&1 || true
  docker network rm "${NAME}" >/dev/null 2>&1 || true
  docker volume rm "${NAME}-repos" "${NAME}-peer" >/dev/null 2>&1 || true
  rm -rf "${STAGE}"
}
trap cleanup EXIT

SCRIPT="$1"
shift

docker build -q -t "${IMAGE}" "${ROOT_DIR}/tests/container" >/dev/null

# Copies the units of a source tree, filled in as Ansible does.
units() {
  mkdir -p "$2"
  cp "$1/launcher/forge-launcher.service" "$2/"
  sed -e 's#{{ forge_control_plane_url }}#http://127.0.0.1:8080#' \
    "$1/infra/ansible/templates/forge-agent.service.j2" >"$2/forge-agent.service"
}

mkdir -p "${STAGE}/bin" "${STAGE}/ansible"
cp "${ROOT_DIR}"/infra/ansible/files/* "${STAGE}/ansible/"
cp "${ROOT_DIR}"/bin/forge "${ROOT_DIR}"/bin/forge-* "${STAGE}/bin/"
cp "${ROOT_DIR}"/tests/container/* "${STAGE}/"
units "${ROOT_DIR}" "${STAGE}/units"

if [[ "${SCRIPT}" == "upgrade.py" ]]; then
  # The published binaries of the last release, with the units of its tag.
  RELEASE="v2.0.0"
  RELEASE_SHA256="3e7300c716772c63b531e05694f41969b539d5713a0dc89b273b848ed8dcefe2"
  curl -fsSL --retry 3 -o "${STAGE}/release.tar.gz" "https://github.com/nelsonramosua/Forge/releases/download/${RELEASE}/forge-linux-amd64.tar.gz"
  echo "${RELEASE_SHA256}  ${STAGE}/release.tar.gz" | sha256sum --check --quiet
  mkdir -p "${STAGE}/old/bin" "${STAGE}/old/source"
  tar -xzf "${STAGE}/release.tar.gz" -C "${STAGE}/old/bin"
  git -C "${ROOT_DIR}" rev-parse -q --verify "refs/tags/${RELEASE}" >/dev/null || git -C "${ROOT_DIR}" fetch -q --depth 1 origin "refs/tags/${RELEASE}:refs/tags/${RELEASE}"
  git -C "${ROOT_DIR}" archive "${RELEASE}" launcher infra/ansible/templates | tar -x -C "${STAGE}/old/source"
  units "${STAGE}/old/source" "${STAGE}/old/units"
fi

start() {
  local name="$1" state
  shift
  docker run -d --name "${name}" --privileged --cgroupns=private \
    --tmpfs /run --tmpfs /run/lock "$@" "${IMAGE}" >/dev/null
  docker cp -q "${STAGE}/." "${name}:/forge-test/"
  for _ in $(seq 1 50); do
    state="$(docker exec "${name}" systemctl is-system-running 2>/dev/null || true)"
    if [[ "${state}" == "running" || "${state}" == "degraded" ]]; then break; fi
    sleep 0.2
  done
}

if [[ "${SCRIPT}" == "two_workers.py" ]]; then
  # A second worker on the same network. It shares the test repositories and a socket for commands.
  docker network create "${NAME}" >/dev/null
  SHARED=(--network "${NAME}" -v "${NAME}-repos:/srv/repos" -v "${NAME}-peer:/peer")
  start "${NAME}-peer" "${SHARED[@]}"
  docker exec -d "${NAME}-peer" python3 /forge-test/peer.py
  start "${NAME}" "${SHARED[@]}"
else
  start "${NAME}"
fi
docker exec "${NAME}" python3 -u "/forge-test/${SCRIPT}" "$@"
