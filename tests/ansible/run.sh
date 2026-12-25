#!/usr/bin/env bash
# Runs the playbook of the last commit against two disposable containers with systemd, then checks the result. All secrets are generated here. Needs Docker, Ansible and network access. With KEEP=1 the containers stay after a failure.
# shellcheck disable=SC2016 # The single-quoted commands run inside a container.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IMAGE="forge-test-worker:22.04"
NAME="forge-ansible-$$"
CONTROL="${NAME}-control"
WORKER="${NAME}-worker"
STAGE="$(mktemp -d)"
FAILED=0

cleanup() {
  if [[ -n "${KEEP:-}" && "${DONE:-}" != 1 ]]; then
    echo "kept ${CONTROL}, ${WORKER} and ${STAGE}"
    return
  fi
  docker exec "${CONTROL}" bash -c 'systemctl stop forge-control-plane; umount /var/lib/forge; losetup -d "$0"' "${DEVICE:-none}" >/dev/null 2>&1 || true
  docker rm -f "${CONTROL}" "${WORKER}" >/dev/null 2>&1 || true
  docker network rm "${NAME}" >/dev/null 2>&1 || true
  rm -rf "${STAGE}"
}
trap cleanup EXIT

check() {
  local name="$1"
  shift
  if "$@" >"${STAGE}/check.log" 2>&1; then
    echo "PASS  ${name}"
  else
    echo "FAIL  ${name}"
    tail -n 5 "${STAGE}/check.log"
    FAILED=1
  fi
}

on() {
  local machine="$1"
  shift
  docker exec -i "${machine}" bash -euo pipefail -c "$1"
}

address() {
  docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"
}

# Configures both machines at the same time. Neither play needs the other one.
provision() {
  local control=0 worker=0
  ansible-playbook -i "${STAGE}/inventory.ini" "${PLAYBOOK}" --limit control_plane "$@" >"${STAGE}/control.log" 2>&1 &
  local control_job=$!
  ansible-playbook -i "${STAGE}/inventory.ini" "${PLAYBOOK}" --limit workers "$@" >"${STAGE}/worker.log" 2>&1 || worker=$?
  wait "${control_job}" || control=$?
  if ((control || worker)); then
    tail -n 40 "${STAGE}/control.log" "${STAGE}/worker.log"
    return 1
  fi
}

started() {
  on "${CONTROL}" 'systemctl show -p MainPID forge-control-plane caddy prometheus'
  on "${WORKER}" 'systemctl show -p MainPID forge-launcher forge-agent forge-exporter'
}

# A clone has no local vault, inventory or Terraform state.
git clone -q "${ROOT_DIR}" "${STAGE}/forge"
PLAYBOOK="${STAGE}/forge/infra/ansible/playbook.yml"
export ANSIBLE_LOCALHOST_WARNING=False TMPDIR="${STAGE}/tmp"
mkdir "${TMPDIR}"

docker build -q -t "${IMAGE}" "${ROOT_DIR}/tests/container" >/dev/null
docker network create "${NAME}" >/dev/null
for machine in "${CONTROL}" "${WORKER}"; do
  docker run -d --name "${machine}" --network "${NAME}" --cpus 3 --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "${IMAGE}" >/dev/null
done
sleep 3
for machine in "${CONTROL}" "${WORKER}"; do
  on "${machine}" 'userdel forge; rm -rf /var/lib/forge-agent'
done
on "${WORKER}" 'systemctl unmask systemd-resolved; systemctl start systemd-resolved' >/dev/null 2>&1 # As on a cloud image.
DEVICE="$(on "${CONTROL}" 'truncate -s 200M /data.img; losetup -f --show /data.img')"

TOKEN="$(openssl rand -hex 20)"
cat >"${STAGE}/inventory.ini" <<EOF
[control_plane]
forge-control-plane ansible_host=${CONTROL} forge_base_domain=forge.localhost forge_control_plane_private_ip=$(address "${CONTROL}") forge_data_device=${DEVICE}

[workers]
forge-worker-1 ansible_host=${WORKER} forge_control_plane_url=http://$(address "${CONTROL}"):8080 forge_agent_address=$(address "${WORKER}")

[all:vars]
ansible_connection=community.docker.docker
ansible_user=root
EOF
cat >"${STAGE}/forge/infra/ansible/group_vars/all/test.local.yml" <<EOF
vault_forge_master_key: "$(openssl rand -base64 32)"
vault_forge_agent_tokens: { forge-worker-1: "$(openssl rand -hex 32)" }
vault_forge_admin_token: "$(openssl rand -hex 32)"
vault_forge_github_webhook_secret: "$(openssl rand -hex 32)"
vault_grafana_admin_password: "$(openssl rand -hex 16)"
vault_cloudflare_api_token: "${TOKEN}"
forge_caddy_dns_cloudflare_enabled: true
forge_allowed_repos: [example/app]
EOF

ansible-playbook -i "${STAGE}/inventory.ini" "${PLAYBOOK}" --limit control_plane >"${STAGE}/control.log" 2>&1 || true
check "a deploy without an alert receiver is refused and says why" grep -q "set forge_alerts_disabled" "${STAGE}/control.log"
echo 'vault_forge_alert_webhook_url: "http://127.0.0.1:9099/alerts"' >>"${STAGE}/forge/infra/ansible/group_vars/all/test.local.yml"
if ! provision --diff; then exit 1; fi
echo "PASS  both plays finish"

check "control-plane services run" on "${CONTROL}" 'systemctl is-active forge-control-plane caddy prometheus prometheus-alertmanager grafana-server forge-backup.timer'
check "worker services run" on "${WORKER}" 'systemctl is-active forge-launcher forge-agent forge-exporter forge-data-backup.timer'
check "the worker is online" on "${CONTROL}" 'for _ in $(seq 20); do curl -fsS http://127.0.0.1:8080/metrics | grep -qx "forge_agents_online 1" && exit; sleep 1; done; exit 1'
check "Prometheus reaches every target" on "${CONTROL}" 'for _ in $(seq 40); do curl -fsS "http://127.0.0.1:9090/api/v1/query?query=sum(up)" | grep -q "\"2\"" && exit; sleep 1; done; exit 1'
check "alert rules are loaded" on "${CONTROL}" 'curl -fsS http://127.0.0.1:9090/api/v1/rules | grep -q ForgeAppsDown'
check "only the expected ports are open to the network" on "${CONTROL}" 'open="$(ss -Hltn | awk "{print \$4}" | grep -v "^127\." | grep -v "^\[::1\]" | sed "s/.*://" | sort -nu | xargs)"; echo "${open}"; [ "${open}" = "80 443 3000 8080" ]'
check "the database is on its own volume" on "${CONTROL}" "[ \"\$(findmnt -no SOURCE --target /var/lib/forge/forge.db)\" = ${DEVICE} ]"
check "a backup exists" on "${CONTROL}" 'ls /var/backups/forge/forge-*.db.gz'
check "the Cloudflare module is in Caddy" on "${CONTROL}" 'caddy list-modules | grep -q dns.providers.cloudflare'
check "Caddy has the Cloudflare token" on "${CONTROL}" "tr '\\0' '\\n' </proc/\$(systemctl show -p MainPID --value caddy)/environ | grep -q ${TOKEN}"
check "systemd and the journal do not show it" on "${CONTROL}" "[ \"\$({ systemctl show caddy; journalctl --no-pager; } | grep -c ${TOKEN})\" = 0 ]"
check "the control plane has a memory limit" on "${CONTROL}" '[ "$(systemctl show -p MemoryMax --value forge-control-plane)" = 536870912 ]'
check "the data of apps can be backed up" on "${WORKER}" 'systemctl start forge-data-backup && curl -fsS http://127.0.0.1:9108/metrics | grep -q "^forge_data_backup_timestamp_seconds "'
check "apps can have networks of their own" on "${WORKER}" 'nft list map inet forge ports; [ "$(cat /proc/sys/net/ipv4/ip_forward)" = 1 ]; [ -s /etc/sysctl.d/60-forge.conf ]; ss -Hlnu | grep -q 198.18.0.1:53'
check "the source is private and has no local files" on "${WORKER}" '[ "$(stat -c %a /opt/forge-src)" = 700 ]; [ ! -e /opt/forge-src/infra/ansible/group_vars/all/test.local.yml ]; ! ls /tmp/forge-src*'
check "the source archive is gone" test -z "$(ls "${TMPDIR}")"

before="$(started)"
check "a second run succeeds" provision --diff
check "a second run changes no binary and restarts nothing" test "${before}" = "$(started)"
on "${WORKER}" 'touch /opt/forge-src/left-over'
git -C "${STAGE}/forge" -c user.name=test -c user.email=test@localhost commit -q --allow-empty -m "Same code"
check "a commit with the same code is built again" provision --diff
check "the old source is gone" on "${WORKER}" '[ ! -e /opt/forge-src/left-over ]'
check "the same code restarts nothing" test "${before}" = "$(started)"
check "a dry run works" provision --check --diff
[[ "${FAILED}" == 1 ]] || DONE=1
exit "${FAILED}"
