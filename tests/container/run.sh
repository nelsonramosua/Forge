#!/usr/bin/env bash
# Runs a test script inside a disposable privileged container with the real systemd units. Usage: run.sh SCRIPT [ARGS...]
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IMAGE="forge-test-worker:22.04"
NAME="forge-test-$$"
STAGE="$(mktemp -d)"

cleanup() {
  docker rm -f "${NAME}" >/dev/null 2>&1 || true
  rm -rf "${STAGE}"
}
trap cleanup EXIT

SCRIPT="$1"
shift

docker build -q -t "${IMAGE}" "${ROOT_DIR}/tests/container" >/dev/null

mkdir -p "${STAGE}/bin" "${STAGE}/units" "${STAGE}/ansible"
cp "${ROOT_DIR}"/infra/ansible/files/* "${STAGE}/ansible/"
cp "${ROOT_DIR}"/bin/forge-* "${STAGE}/bin/"
cp "${ROOT_DIR}"/tests/container/* "${STAGE}/"
if [[ -f "${ROOT_DIR}/launcher/forge-launcher.service" ]]; then
  cp "${ROOT_DIR}/launcher/forge-launcher.service" "${STAGE}/units/"
fi
sed -e 's#{{ forge_control_plane_url }}#http://127.0.0.1:8080#' \
  "${ROOT_DIR}/infra/ansible/templates/forge-agent.service.j2" >"${STAGE}/units/forge-agent.service"

docker run -d --name "${NAME}" --privileged --cgroupns=private \
  --tmpfs /run --tmpfs /run/lock "${IMAGE}" >/dev/null
docker cp -q "${STAGE}/." "${NAME}:/forge-test/"
for _ in $(seq 1 50); do
  state="$(docker exec "${NAME}" systemctl is-system-running 2>/dev/null || true)"
  if [[ "${state}" == "running" || "${state}" == "degraded" ]]; then break; fi
  sleep 0.2
done
docker exec "${NAME}" python3 -u "/forge-test/${SCRIPT}" "$@"
