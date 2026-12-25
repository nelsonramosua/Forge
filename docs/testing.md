# Forge Test Plan

## Local

```sh
make clean
make build
make test
go test -race ./...
go vet ./...
cargo clippy --manifest-path launcher/Cargo.toml --all-targets -- -D warnings
```

For closer CI parity, run these if the tools are installed locally:

```sh
golangci-lint run --timeout=5m
govulncheck ./...
```

Test the admin console:

```sh
python3 -m unittest discover tests/console
```

Test the C parser of the agent. The fuzzer needs clang and runs each target for a minute; `FUZZ_SECONDS` changes that:

```sh
make test-agent
make fuzz-agent
```

Run the local end-to-end harness:

```sh
scripts/e2e-local.sh
```

It starts the real control plane, agent and launcher in a disposable privileged Ubuntu 22.04 container with systemd, sends a signed GitHub-style webhook, waits for the deployment to become `running` and stops it again. It needs Docker, cgroup v2 and Linux 6.5 or newer on the host.

The other container tests use a fake control plane and can run at the same time:

```sh
tests/container/run.sh isolation.py    # apps and hostile builds try to reach tokens, secrets, files and processes
tests/container/run.sh lifecycle.py    # limits, logs, stop, agent and launcher restarts
tests/container/run.sh resilience.py   # open requests during a stop, crashed apps, apps that keep crashing
tests/container/run.sh builds.py       # build limits, timeouts, output, agent crash
tests/container/run.sh state.py        # updates, cancels, killed agent and control plane, crashed app
tests/container/run.sh backup.py       # backup job and restore
tests/container/run.sh protocol.py     # heartbeats, lost reports, damaged responses, limits
tests/container/run.sh two_workers.py  # two workers: spreading, a cut network, revoking one
tests/container/run.sh network.py      # what apps and builds can reach, name lookups, ports
tests/container/run.sh data.py         # persistent data: updates, restarts, builds, missing and forgotten data
tests/container/run.sh data_backup.py  # backups of data that is being written, hostile files, killed job, restore
tests/container/run.sh upgrade.py      # upgrade from the published v3.0.0, needs network access
tests/container/run.sh trees.py        # hostile and large trees, state that must not pass between apps
tests/container/run.sh fail_closed.py  # refused requests, and hosts without cgroups, namespaces or a recent kernel
```

Security checks covered by unit/E2E tests:

- Control-plane startup fails if required tokens, webhook secret, master key, or repository allowlist are missing.
- GitHub webhooks require `X-Hub-Signature-256` with the secret of that repository, `X-GitHub-Event: push`, an allowed `owner/repo`, an allowed branch, and a hex commit SHA that is the tip of the branch. A repeated delivery creates no deployment.
- An app name and its secrets belong to one repository, and `forge.yaml` must be a regular file of at most 64 KiB.
- The admin console rejects changes from other origins, including other apps on the same base domain.
- Manual deployments reject unknown repos/branches, resolve HEAD server-side, and do not create a deployment if manifest cloning fails.
- Rollbacks create a new deployment from the source deployment's stored `repo_url` and `commit_sha`, then re-parse `forge.yaml` at that commit.
- Repository credentials can be stored at repo or owner/org scope; repo-level credentials override owner-level credentials, and neither logs nor task payload APIs expose plaintext tokens.
- Admin-managed allowed repos are stored separately from startup `FORGE_ALLOWED_REPOS`; config-sourced repos remain read-only through the API/UI.
- Deployments use dynamically allocated app ports from `20000-39999`.
- `forge.yaml` parsing rejects unknown fields and accepts normal quoted YAML values.
- Builds and apps require isolation; there is no fallback.

## Infrastructure

Terraform stacks are split by cloud:

```sh
terraform -chdir=infra/terraform/oci fmt -check
terraform -chdir=infra/terraform/oci validate
terraform -chdir=infra/terraform/aws fmt -check
terraform -chdir=infra/terraform/aws validate
```

Run the playbook of the last commit against two disposable containers, twice, and test the alert rules:

```sh
tests/ansible/run.sh
promtool test rules tests/ansible/alerts_test.yml
```

`terraform validate` requires `terraform init`; without access to the state use `terraform init -backend=false`.
If OCI returns NAT or DNS quota errors, use the Free Tier defaults documented in [oci-deploy.md](oci-deploy.md): `create_nat_gateway=false`, `worker_assign_public_ip=true`, `create_dns_zone=false`, and `manage_dns_records=false`.
If OCI returns `Out of host capacity`, try `infra/terraform/oci/capacity-a1-min.tfvars.example`, then `capacity-e2-control-a1-worker.tfvars.example`.
If both profiles fail, try again later.

## OCI Post-Deploy

```sh
curl -fsS https://BASE_DOMAIN/healthz
curl -fsS http://CONTROL_PLANE_PUBLIC_IP:3000/api/health
ssh ubuntu@CONTROL_PLANE_PUBLIC_IP 'curl -fsS http://127.0.0.1:8080/healthz'
ssh ubuntu@CONTROL_PLANE_PUBLIC_IP 'curl -fsS http://127.0.0.1:2019/config/'
ssh ubuntu@CONTROL_PLANE_PUBLIC_IP 'curl -fsS http://WORKER_PRIVATE_IP:9108/metrics'
```

## Failure Cases

- Missing app secret: deployment should fail or app should fail health checks, and SSE should show the app error.
- Invalid build command: build task should enter `failed`.
- Invalid health path: run task should enter `failed`.
- Stopped worker: new deployments remain `pending` until an agent comes back online.
- Unsigned webhook: request should return `401`.
- Repo not in the effective allowlist (`FORGE_ALLOWED_REPOS` plus admin-managed allowed repos): request should return `403`.
- Unsafe commit SHA such as `--help`: request should return `400`.

## Real Caddy

The route test needs a Caddy binary and is skipped without one. It uses ports 22019 and 22080 on loopback:

```sh
FORGE_TEST_CADDY="$(command -v caddy)" go test -count=1 ./control-plane/internal/proxy
```
