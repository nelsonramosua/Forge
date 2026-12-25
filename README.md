# Forge

Forge is a self-hosted deployment platform. You push a commit to GitHub, and Forge builds and runs your application on your own infrastructure - no third-party platform required.

Think of it as a stripped-down Render or Fly.io that you own entirely: one server runs the control plane, one or more servers run your apps, and a reverse proxy routes traffic automatically with TLS.

![A push deploys an app. A hostile app on the same machine cannot read its secret or files, call it, or take its memory.](docs/demo.gif)

A real run, recorded with `scripts/record-demo.sh`. A local repository stands in for GitHub, and the script sends the webhook.

---

## How it works in plain terms

1. You add a `forge.yaml` file to your repository describing how to build and run your app.
2. You configure a GitHub webhook pointing to your Forge instance.
3. Every push to your allowed branch triggers a deployment:
   - Forge clones your repository.
   - Builds it using the commands you defined.
   - Starts the application process.
   - Runs health checks to confirm it is live.
   - Updates the reverse proxy so traffic reaches it at `your-app.yourdomain.com`.
4. Logs stream in real time. If the health checks fail, Forge marks the deployment failed, stops what is left of it and tries again up to three times. An app that has run for 10 minutes gets its retries back. The previous version keeps serving until the new one is healthy.

Forge also exposes a public status page at `/`, a public aggregate status endpoint at `/api/v1/status`, and a reserved `admin` subdomain for the bundled admin console example in `examples/forge-admin`.

That is the entire lifecycle. No containers, no Kubernetes, no Docker daemon — just Linux processes, cgroups, and a Go binary orchestrating everything.

---

## Architecture

```
GitHub
  │  push webhook (HMAC-SHA256)
  ▼
┌─────────────────────────────────────────────────────────────────────┐
│  Control Plane  (Go)                                                │
│                                                                     │
│  ┌──────────────┐  ┌─────────────┐  ┌─────────────────────────┐     │
│  │  HTTP Server │  │  Scheduler  │  │  SQLite WAL (state)     │     │
│  │  - webhook   │  │  - polls DB │  │  - agents               │     │
│  │  - SSE logs  │  │  - picks    │  │  - deployments          │     │
│  │  - admin API │  │    agent    │  │  - tasks + events       │     │
│  │  - /metrics  │  │  - creates  │  │  - encrypted secrets    │     │
│  └──────┬───────┘  │    tasks    │  └─────────────────────────┘     │
│         │          └─────────────┘                                  │
│         │  AES-256-GCM vault (secrets at rest)                      │
└─────────┼───────────────────────────────────────────────────────────┘
          │ HTTP (private VPC)
          │ poll + task claim + log events + heartbeat
          ▼
┌───────────────────────────────────────────────────────┐
│  Worker Node                                          │
│                                                       │
│  ┌────────────────────────────────────────────────┐   │
│  │  forge-agent  (C11)                            │   │
│  │  - long-polls /api/v1/agents/{id}/tasks        │   │
│  │  - streams stdout/stderr back to control plane │   │
│  │  - health-checks deployed apps                 │   │
│  │  - asks forge-launcher to build, run and stop  │   │
│  │  - exposes Prometheus metrics via Unix socket  │   │
│  └───────────────┬────────────────────────────────┘   │
│                  │ Unix socket                        │
│  ┌───────────────▼────────────────────────────────┐   │
│  │  forge-launcher  (Rust, root)                  │   │
│  │  - one UID, cgroup, network per app            │   │
│  │  - owns deployment trees and app output        │   │
│  └───────────────┬────────────────────────────────┘   │
│                  │ clone3                             │
│  Builds and apps (own UID; apps bound to $PORT)       │
└───────────────────────────┬───────────────────────────┘
                            │ private IP:port
                            ▼
┌───────────────────────────────────────────────┐
│  Caddy  (reverse proxy)                       │
│  - dynamic JSON config via Admin API :2019    │
│  - On-Demand TLS per subdomain                │
│  - routes: app-name.base-domain -> worker:port│
└───────────────────────────────────────────────┘
          │ HTTPS
          ▼
       Internet

┌──────────────────────────────────────────────┐
│  Observability (on control-plane host)       │
│  - Prometheus scrapes :8080 + worker :9108   │
│  - forge-exporter bridges Unix socket -> HTTP│
│  - Alertmanager: health, routes, backups     │
│  - Grafana dashboard                         │
└──────────────────────────────────────────────┘
```

The same architecture as a diagram:

```mermaid
flowchart TB
  github["GitHub<br/>push webhook"]
  users["Internet<br/>HTTPS users"]

  subgraph cp["Control-plane host"]
    caddy["Caddy<br/>TLS and app routes,<br/>Admin API on loopback"]
    server["forge-control-plane (Go) :8080<br/>API, webhooks, scheduler,<br/>health probes, route sync"]
    db[("SQLite on its own volume<br/>state and encrypted secrets")]
    backup["forge-backup<br/>daily verified copy"]
    obs["Prometheus, Alertmanager,<br/>Grafana"]
  end

  subgraph worker["Worker host"]
    agent["forge-agent (C11, unprivileged)<br/>git, health checks, logs"]
    launcher["forge-launcher (Rust, root)<br/>UIDs, cgroups, namespaces"]
    build["Build commands<br/>UID of the app, no secrets"]
    app["App<br/>own UID, cgroup and namespaces"]
    exporter["forge-exporter<br/>:9108"]
  end

  receiver["Alert webhook"]

  github -->|"signed webhook"| caddy
  users --> caddy
  caddy -->|"base domain"| server
  caddy -->|"app domains"| app
  server -->|"routes"| caddy
  server <--> db
  db --> backup
  agent -->|"tasks, heartbeats,<br/>output, results"| server
  agent -->|"Unix socket"| launcher
  launcher --> build
  launcher --> app
  agent -->|"health checks"| app
  server -->|"health probes"| app
  exporter -->|"Unix socket"| agent
  obs -->|"scrapes"| server
  obs -->|"scrapes"| exporter
  obs --> receiver
```

---

## Deployment lifecycle (step by step)

```
GitHub push
    │
    ▼
POST /api/v1/webhook/github
    │  verify X-Hub-Signature-256 with the secret of that repository
    │  check repo in the effective allowlist
    │  check branch in FORGE_ALLOWED_BRANCHES
    │  validate commit SHA format (40 or 64 hex chars)
    │  git clone --depth=1; ignore the push if its commit is no longer the branch tip
    │  read forge.yaml (regular file, 64 KiB at most, unknown fields rejected)
    │  claim the app name for this repository, or reject the deployment
    │
    ▼
deployments row: status=pending
    │
    ▼ scheduler tick (every 2s)
    │  list pending deployments
    │  list online agents (heartbeat within last 15s)
    │  pick agent with most free CPU+RAM above requirements
    │  create task: type=build, status=pending
    │  deployment -> status=building
    │
    ▼ agent poll (the request waits up to 25s for work)
    │  claim task (one SQLite transaction)
    │  forge-launcher prepare: new empty tree
    │  git clone / git fetch + checkout commit SHA
    │  forge-launcher handoff: tree -> app UID, commit SHA recorded
    │  for each build command:
    │    forge-launcher build: /bin/sh -lc "{command}"
    │      as the app UID, in a cgroup and namespaces, with a deadline
    │    poll output -> POST /api/v1/tasks/{id}/events
    │
    ▼ POST /api/v1/tasks/{id}/complete  status=succeeded
    │  control plane: create task: type=run
    │  deployment -> status=deploying
    │
    ▼ agent poll
    │  control plane decrypts the secrets for this task -> agent injects them as env vars
    │  inject PORT env var (allocated from 20000-39999)
    │  forge-launcher run: check the SHA, then /bin/sh -lc "{run.command}"
    │    in its own UID, cgroup and namespaces
    │  poll app logs from the launcher -> control plane
    │  health check loop:
    │    GET http://{app address}:{port}{health.path}
    │    retry × health.retries with health.interval sleep
    │
    ▼ POST /api/v1/tasks/{id}/complete  status=succeeded  port=XXXXX
    │  control plane:
    │    POST http://127.0.0.1:2019/load  (Caddy JSON config)
    │    add route: {app}.{base-domain} -> {worker-ip}:{port}
    │    deployment -> status=running
    │    the previous deployment stops only after Caddy has the new route
    │
    ▼ SSE event published to all /api/v1/events subscribers
    │
    ▼ app is live at https://{app}.{base-domain}
```

If the health checks fail or the app exits before it is live, the agent stops what is left and reports `failed`; the previous deployment keeps its route. If a live app exits, the launcher starts it again in the same place after 1, 2, 4, 8 and 16 seconds, without a new build. An app that does not recover fails after three failed probes in a row, and the control plane then builds and starts it again.

A stop, also of the old version after an update, sends `SIGTERM` to every process of the app and kills what is left after 10 seconds, so open requests can finish.

Manual deployments use the same manifest parsing and scheduling path. `POST /api/v1/deployments` validates the repo and branch, resolves HEAD inside the control plane when no commit is supplied, parses `forge.yaml`, creates a pending deployment, and returns the resolved deployment view. Rollbacks create a new deployment from the selected deployment's stored `repo_url` and `commit_sha`, then re-parse `forge.yaml` at that commit.

---

## Components in detail

### Control plane (`control-plane/`, Go)

| Package | Responsibility |
|---|---|
| `server` | HTTP mux, webhook validation, SSE hub, scheduler loop, task/agent/secret handlers |
| `store` | SQLite WAL via `modernc.org/sqlite` — every value is a bound parameter |
| `vault` | AES-256-GCM encryption of secrets at rest; AAD binds ciphertext to `app:key` |
| `proxy` | Caddy Admin API client — reads the current config and loads a new one if the routes differ |
| `forgeyaml` | `gopkg.in/yaml.v3` parser with `KnownFields(true)` + full validation |
| `config` | Env-var loader; startup fails closed if any required secret is missing |

Every change of state is one SQLite transaction: it updates the deployment, closes its task and creates the next one or a stop. These rules follow:

- A deployment that fails, is cancelled or is replaced gets a stop task if anything was started for it. A stop is repeated until the agent confirms it, and a retry waits for it.
- Only a confirmed stop leaves the state `stopping`, so an app that was stopped does not come back by itself.
- A new deployment cancels older ones of the same app that are not live yet. Only the newest deployment of an app can be retried; use rollback for the others.
- An agent asks for work only when it has none. Tasks it had started before a crash therefore fail, and stops go back to its queue, as soon as it is back.
- Every 30 seconds the control plane probes the running apps and compares the routes in Caddy with its own state. While something is wrong it does so every 5 seconds. The metric `forge_routes_in_sync` is `0` while Caddy cannot be updated.

The scheduler runs as a goroutine on a 2-second ticker. It selects pending deployments, scores online agents by `free_cpu + free_memory_GB`, and assigns the highest-scoring one that meets the resource requirements. The task poll endpoint uses long-polling (25s default) and looks for new work every 500 ms, so agents get it quickly.

Agent and admin tokens are compared with `crypto/subtle.ConstantTimeCompare` to prevent timing attacks. GitHub webhook signatures are verified with `crypto/hmac`.

### Agent (`agent/src/forge_agent.c`, C11)

A single-process, poll-driven worker. Key design points:

- **HTTP client**: hand-rolled over raw TCP sockets (`connect_tcp`), with a total deadline per request: 30 s, or 60 s when it waits for work. No libcurl dependency.
- **JSON parser**: custom recursive-descent parser (`json_parser.c/h`) with typed tree (`JSON_OBJECT`, `JSON_ARRAY`, `JSON_STRING`, `JSON_NUMBER`, `JSON_BOOL`, `JSON_NULL`), correct UTF-16 surrogate pair handling, and `json_value_as_string` that returns `false` on truncation.
- **Task execution**: git is the only program the agent starts. It gets an explicit environment, never the agent's own, inherits no descriptors and only runs before the first build command. `forge-launcher` runs build commands and apps.
- **Control plane connection**: a thread sends a heartbeat every 5 seconds with the task in progress, which renews its lease. The result of a task is sent until the control plane accepts it. Requests use HTTP/1.0 with a total deadline, and a response only counts if its length is right. Task contents never go to the log.
- **Timeouts**: `FORGE_BUILD_TIMEOUT` limits a whole build and is enforced by the launcher, which kills the cgroup. `FORGE_GIT_TIMEOUT` limits each git command, including its helpers.
- **Health checks**: plain TCP connect + raw HTTP/1.1 GET to `{app address}:{port}{path}`, counted only while the launcher reports the app itself as running.
- **Logs**: `app_log_thread` polls the launcher, which buffers 64 KiB per deployment. Apps never wait: the oldest output is dropped. Builds do wait, so their output is complete.
- **Metrics**: Unix socket HTTP server (`SOCK_STREAM`, `AF_UNIX`) serves Prometheus text format; `chmod 0660` on socket path.

### Launcher (`launcher/`, Rust)

The only privileged component on a worker. It accepts one bounded JSON request per connection on a Unix socket, only from the agent, and never a path. Each app, and each command of its build, runs as UID `1000000000 + deployment ID` in its own PID, mount, IPC, UTS and network namespaces and its own cgroup (`memory.max`, no swap, `cpu.max`, `pids.max`), without capabilities, and sees no other deployment's files. If any step is unavailable the deploy fails; there is no unisolated mode. Apps stop when the launcher stops and survive an agent restart. An app is reachable only on its `PORT` and reaches neither other apps on the worker nor the worker itself. Requires cgroup v2, systemd, nftables, IPv4 forwarding and Linux 6.5 or newer. Design and limits: [`docs/adr/forge-launcher.md`](docs/adr/forge-launcher.md) and [`docs/adr/app-network.md`](docs/adr/app-network.md).

### Reverse proxy (Caddy)

Caddy is configured at startup via `infra/ansible/templates/Caddyfile.j2` with `on_demand_tls`. The control plane compares the routes in Caddy with the running deployments and, if they differ, calls `POST /load` on the Caddy Admin API (`:2019`, localhost-only) with a new full config. Each app has one route:

```json
{
  "@id": "forge-{app-name}",
  "match": [{"host": ["{app}.{base-domain}"]}],
  "handle": [{"handler": "reverse_proxy", "upstreams": [{"dial": "{worker-ip}:{port}"}]}],
  "terminal": true
}
```

The `@id` prefix `forge-` marks the routes that Forge owns; it leaves all others as they are. The `/api/v1/tls/ask` endpoint gates On-Demand TLS issuance: Caddy only requests a certificate for a domain if the control plane confirms it has a running deployment.

For Cloudflare-hosted zones, you can enable DNS-01 automation with `forge_caddy_dns_cloudflare_enabled=true` and `vault_cloudflare_api_token` in Ansible vault. This removes ACME dependency on public reachability of ports `80` and `443` during certificate validation.

### Observability

- **`/metrics`** on the control plane exposes `forge_deployments{status}`, `forge_tasks{status}`, `forge_apps{state}`, `forge_agents_online`, `forge_routes_in_sync`, `forge_last_backup_timestamp_seconds` and the counter `forge_deployment_failures_total`.
- **`forge-exporter`** bridges the agent's Unix socket metrics (cpu, memory, running processes, last heartbeat) to an HTTP endpoint at `:9108` for Prometheus to scrape.
- **Alerts** (`observability/alerts.yml`): control plane or workers down, routes out of sync, apps down, failed deployments and missing backups. They go to a webhook you configure; the playbook refuses to run without one unless `forge_alerts_disabled` is set.
- **Retention**: each log line is pruned 30 days after it was written.
- **Backups**: the database is copied every day and before updates, see [docs/operations.md](docs/operations.md).

### Infrastructure

Two independent Terraform stacks under `infra/terraform/`:

| | AWS | OCI |
|---|---|---|
| Control plane | `t3.micro`, public subnet | `VM.Standard.A1.Flex` (ARM), public subnet |
| Worker | `t3.micro`, private subnet | `VM.Standard.A1.Flex` (ARM), own subnet with a public IP |
| Worker outbound | NAT gateway, which costs money; `create_nat_gateway=false` uses a public IP instead | public IP; `create_nat_gateway=true` with `worker_assign_public_ip=false` uses a NAT gateway instead |
| DNS | Route53 A records (optional) | OCI DNS (optional) |

Workers accept no connections from the internet, even when they have a public IP for outbound traffic. They communicate with the control plane over the VPC private network. Only ports 80/443 (Caddy), 22 (SSH from admin CIDR), 3000 (Grafana from admin CIDR), and 8080 (control plane API from VPC CIDR) are open on the control plane. Workers only accept connections from the control plane (on OCI, from the whole VCN): ports 22 (SSH), 9108 (exporter) and 20000-39999 (app ports for Caddy proxying).

The database is on its own volume, and neither a new machine image nor `terraform destroy` removes it or the control plane. Prometheus and Alertmanager listen only on loopback.

Ansible bootstraps both hosts: compiles the last commit with pinned Go and Rust versions, renders `ansible-vault`-encrypted env files, installs and enables `systemd` units for `forge-control-plane`, `forge-launcher`, `forge-agent`, `forge-exporter`, Caddy, Prometheus, Alertmanager, and Grafana.

---

## forge.yaml reference

```yaml
name: myapp               # subdomain prefix: myapp.yourdomain.com
runtime: python3.11       # informational; determines worker baseline toolchain

build:
  commands:               # run in order; any non-zero exit aborts the deployment
    - python3 -m venv .venv
    - . .venv/bin/activate && pip install -r requirements.txt

run:
  command: . .venv/bin/activate && uvicorn app:main --host 0.0.0.0 --port $PORT
  port: 8000              # must be >= 1024; $PORT env var is injected at runtime

resources:
  memory: 256M            # cgroup memory.max (K/Ki/M/Mi/G/Gi), for the build too
  cpu: 0.5                # cgroup cpu.max quota (cpu cores)

health:
  path: /health           # must start with /
  interval: 10s           # time between checks (Go duration)
  timeout: 3s             # HTTP connect+read timeout
  retries: 3              # checks before marking failed

data: true                # optional: a directory in $DATA_DIR that outlives deployments

env:                      # secret keys to inject; values stored encrypted in vault
  - DATABASE_URL
  - SECRET_KEY
```

---

## Quick start

```sh
# Build everything
make build
make test

# Check release metadata
./bin/forge-control-plane --version
./bin/forge-exporter --version
./bin/forge-launcher --version

# Generate credentials
export FORGE_MASTER_KEY="$(openssl rand -base64 32)"
AGENT_TOKEN="$(openssl rand -hex 32)"
export FORGE_ADMIN_TOKEN="$(openssl rand -hex 32)"
export FORGE_GITHUB_WEBHOOK_SECRET="$(openssl rand -hex 32)"
export FORGE_ALLOWED_REPOS=your-github-user/your-repo
export FORGE_ALLOWED_BRANCHES=main
export FORGE_BASE_DOMAIN=forge.localhost

# Enroll one worker; its agent gets FORGE_AGENT_TOKEN=$AGENT_TOKEN
mkdir -p data
cat > data/agents.json <<EOF
[{"id": "worker-1", "token_sha256": "$(printf %s "$AGENT_TOKEN" | sha256sum | cut -d' ' -f1)",
  "address": "10.0.0.5", "cpu": 2, "memory_bytes": 2147483648, "admin_app": true}]
EOF
export FORGE_AGENTS_FILE=data/agents.json

# Terminal 1 — control plane
FORGE_ADDR=:8080 FORGE_DB_PATH=data/forge.db FORGE_WORK_DIR=data/work \
  make run-control-plane

```

Builds and apps need `forge-launcher`, which runs as root under systemd, so a worker does not run directly on a development machine. The end-to-end test starts a complete one in a disposable container (needs Docker), fires a signed webhook, waits for `running` and stops the app again:

```sh
scripts/e2e-local.sh
```

---

## Command line

`forge` manages an installation from your own machine. Build it with `make build-cli`, or take it from a release.

```sh
export FORGE_URL=https://forge.example.com
export FORGE_ADMIN_TOKEN_FILE=~/.config/forge/token

forge deploy me/shop                  # deploy the newest commit, show its output, fail if it fails
forge apps
forge logs shop -f
forge secrets set shop API_KEY < key.txt
forge rollback 41
```

`forge help` lists every command. The token is sent only over HTTPS or to your own machine, and output of apps cannot control your terminal.

## API reference

All admin endpoints require `Authorization: Bearer $FORGE_ADMIN_TOKEN`. Agent endpoints require `Authorization: Bearer` with the token of that agent; an agent only reaches its own ID and tasks.

| Method | Path | Auth | Description |
|---|---|---|---|
| `POST` | `/api/v1/webhook/github` | webhook HMAC | Trigger a deployment from a GitHub push event |
| `GET` | `/api/v1/status` | none | Public aggregate status for the base landing page |
| `GET` | `/api/v1/events` | admin | SSE stream of deployment and log events |
| `GET` | `/api/v1/agents` | admin | List online agents |
| `GET` | `/api/v1/apps` | admin | List the latest deployment per app |
| `GET` | `/api/v1/deployments` | admin | List recent deployments (last 100) |
| `POST` | `/api/v1/deployments` | admin | Trigger a manual deployment from an allowed repo/branch |
| `GET` | `/api/v1/deployments/{id}/logs` | admin | Stored output of a deployment; `page` and `limit` (default 200) |
| `POST` | `/api/v1/deployments/{id}/rollback` | admin | Create a new deployment from a previous deployment commit |
| `POST` | `/api/v1/deployments/{id}/retry` | admin | Requeue the newest deployment of an app if it failed or was stopped; `409` while its old process still has to stop |
| `DELETE` | `/api/v1/deployments/{id}` | admin | Stop a deployment in any state, including its retries; `202` until the worker confirms |
| `PUT` | `/api/v1/apps/{app}/secrets/{key}` | admin | Encrypt and store a secret; before the first deployment, send `repo` too |
| `DELETE` | `/api/v1/apps/{app}/secrets/{key}` | admin | Delete a secret |
| `DELETE` | `/api/v1/apps/{app}` | admin | Release an app name and delete its secrets; the app must be stopped |
| `GET` | `/api/v1/apps/{app}/secrets` | admin | List secret key names (not values) |
| `GET` | `/api/v1/apps/{app}/domains` | admin | List the additional [domains](docs/operations.md#domains) of an app |
| `PUT`, `DELETE` | `/api/v1/apps/{app}/domains/{domain}` | admin | Lead a domain to an app or take it away; `409` if another app has it |
| `GET` | `/api/v1/repos` | admin | List allowed repos, source, credential status, and credential scope |
| `POST` | `/api/v1/repos` | admin | Add an admin-managed allowed repo |
| `DELETE` | `/api/v1/repos/{owner}/{repo}` | admin | Remove an admin-managed allowed repo |
| `GET` | `/api/v1/repos/{owner}/{repo}/webhook-secret` | admin | Get the GitHub webhook secret of one repository |
| `PUT` | `/api/v1/repos/{owner}/{repo}/credential` | admin | Store an encrypted GitHub repo token |
| `GET` | `/api/v1/repos/{owner}/{repo}/credential` | admin | Check whether a repo credential exists |
| `DELETE` | `/api/v1/repos/{owner}/{repo}/credential` | admin | Delete a repo credential |
| `PUT` | `/api/v1/repos/{owner}/credential` | admin | Store an encrypted GitHub token for all allowed repos under an owner/org |
| `GET` | `/api/v1/repos/{owner}/credential` | admin | Check whether an owner/org credential exists |
| `DELETE` | `/api/v1/repos/{owner}/credential` | admin | Delete an owner/org credential |
| `GET` | `/api/v1/tls/ask` | none | Tells Caddy whether a host may get a certificate |
| `POST` | `/api/v1/agents/register` | agent | Register at startup |
| `POST` | `/api/v1/agents/{id}/heartbeat` | agent | Report load and the task in progress |
| `GET` | `/api/v1/agents/{id}/tasks` | agent | Wait for the next task |
| `POST` | `/api/v1/agents/{id}/tasks/{task}/repo-credential` | agent | Get the clone token of the assigned task |
| `POST` | `/api/v1/tasks/{id}/events` | agent | Send task output |
| `POST` | `/api/v1/tasks/{id}/complete` | agent | Report the result of a task |
| `GET` | `/healthz` | none | Control plane health check |
| `GET` | `/metrics` | loopback or admin | Prometheus metrics |

---

## Configuration reference

| Variable | Required | Default | Description |
|---|---|---|---|
| `FORGE_MASTER_KEY` | YES | — | 32-byte key (base64, hex, or raw) for AES-256-GCM secret encryption |
| `FORGE_AGENTS_FILE` | YES | — | Control plane: JSON registry of the enrolled workers, read at startup (see [Workers](#workers)) |
| `FORGE_AGENT_TOKEN` | YES | — | Agent: this worker's own token |
| `FORGE_ADMIN_TOKEN` | YES | — | Token for admin API endpoints |
| `FORGE_GITHUB_WEBHOOK_SECRET` | YES | — | Key from which the webhook secret of each repository is derived; never enter it in GitHub |
| `FORGE_ALLOWED_REPOS` | YES | — | Comma-separated startup `owner/repo` allowlist; admin-managed repos can be added later through the admin API/UI |
| `FORGE_ALLOWED_BRANCHES` | — | `main` | Comma-separated branch allowlist |
| `FORGE_ADMIN_APP_NAME` | — | `admin` | App name reserved for the Forge admin console; `admin` is always reserved |
| `FORGE_ADMIN_APP_REPO` | — | — | `owner/repo` allowed to deploy the reserved `admin` subdomain |
| `FORGE_BASE_DOMAIN` | — | `forge.localhost` | Base domain for app subdomains |
| `FORGE_ADDR` | — | `:8080` | Control plane listen address |
| `FORGE_DB_PATH` | — | `data/forge.db` | SQLite database path |
| `FORGE_WORK_DIR` | — | `data/work` | Control-plane temporary clone/work directory |
| `FORGE_BACKUP_DIR` | — | — | Directory of the database backups; when set, their age is exported as a metric |
| `FORGE_CADDY_ADMIN_URL` | — | — | Caddy Admin API URL (e.g. `http://127.0.0.1:2019`) |
| `FORGE_ONLINE_WINDOW` | — | `15s` | How long an agent counts as online after a heartbeat; at least `10s`, because agents send one every 5 s |
| `FORGE_SCHEDULER_TICK` | — | `2s` | Scheduler polling interval |
| `FORGE_TASK_POLL_TIMEOUT` | — | `25s` | How long a request for work waits; at most `50s` |
| `FORGE_TASK_LEASE_TIMEOUT` | — | `15m` | Time without a sign of life after which a task fails; heartbeats renew it while an agent works on it, and it does not run while a deployment waits for a free worker |
| `FORGE_APP_PORT_START` | — | `20000` | Start of app port range |
| `FORGE_APP_PORT_END` | — | `39999` | End of app port range |
| `FORGE_ALLOW_LOCAL_REPOS` | — | `false` | Test-only local repository clone support |
| `FORGE_MAX_SCHEDULE_BATCH` | — | `20` | Max pending deployments considered per scheduler tick |
| `FORGE_COMMIT_STATUS` | — | `false` | Show the state of deployments on their commits on GitHub; see [Private Repositories](#private-repositories) |
| `FORGE_MAX_TASKS_PER_AGENT` | — | `1` | Max active tasks assigned to one agent |
| `FORGE_CONTROL_PLANE_URL` | — | `http://127.0.0.1:8080` | Agent: control plane URL |
| `FORGE_AGENT_ID` | — | hostname | Agent: worker ID, as enrolled |
| `FORGE_AGENT_APP_ROOT` | — | `/var/lib/forge-apps` | Control plane, agent and launcher: deployment trees; every parent must be writable only by root, and both worker units need a matching `ReadWritePaths` |
| `FORGE_DATA_ROOT` | — | `/var/lib/forge-data` | Launcher: persistent data of the apps; every parent must be writable only by root |
| `FORGE_LAUNCHER_SOCKET` | — | `/run/forge-launcher/launcher.sock` | Agent and launcher: Unix socket |
| `FORGE_AGENT_USER` | — | `forge` | Launcher: the only user allowed to connect |
| `FORGE_BUILD_TIMEOUT` | — | `1800` | Agent: max time for all build commands, in seconds |
| `FORGE_GIT_TIMEOUT` | — | `300` | Agent: max time per git command, in seconds |
| `FORGE_MIN_DISK_FREE_PERCENT` | — | `5` | Agent: a build fails at once if less of the disk is free |
| `FORGE_AGENT_POLL_SECONDS` | — | `2` | Agent: pause between two requests for work |
| `FORGE_METRICS_SOCKET` | — | `/tmp/forge-agent-metrics.sock` | Agent: Unix socket for worker metrics |
| `FORGE_EXPORTER_ADDR` | — | `:9108` | Exporter listen address |
| `FORGE_DATA_BACKUP_METRICS` | — | `/var/lib/forge-data-backup/metrics` | Exporter: result of the last backup of app data |
| `FORGE_AGENT_METRICS_SOCKET` | — | `/tmp/forge-agent-metrics.sock` | Exporter source Unix socket |

---

### Workers

The registry in `FORGE_AGENTS_FILE` decides which workers exist. Each entry has these fields:

| Field | Meaning |
|---|---|
| `id` | Worker ID; must equal the agent's `FORGE_AGENT_ID` |
| `token_sha256` | SHA-256 of the worker's token, in hex; every worker needs its own long random token |
| `address` | Literal IPv4 address that Caddy uses to reach the apps; names, loopback and link-local addresses are rejected |
| `cpu`, `memory_bytes` | Most the worker may offer; it can report less |
| `admin_app` | Whether the worker may run the admin console, which holds the admin token |

To revoke a worker, remove its entry and restart the control plane. Its routes are removed too. Ansible writes the file from the inventory and `vault_forge_agent_tokens`.

App secrets stay encrypted in the database. The control plane decrypts them when a worker claims the task that starts the app; tasks store only the names.

### Apps and repositories

`forge.yaml` is limited to 32 build commands of 4096 bytes each, 64 `env` names, health intervals between 10 ms and 1 minute, health timeouts between 10 ms and 10 seconds, and 10 minutes of health checks in total. A secret can have 32 KiB, and all secrets of an app 64 KiB together.

An app name becomes its subdomain, so it must be a DNS label: lowercase letters, digits and hyphens, 63 at most. It belongs to the first repository that deploys it or for which a secret is stored; other repositories get `409`. To store secrets before the first deployment, name the repository:

```sh
curl -X PUT "https://$FORGE_BASE_DOMAIN/api/v1/apps/APP/secrets/KEY" \
  -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"value":"...","repo":"OWNER/REPO"}'
```

To move a name to another repository, for example after a rename on GitHub, stop the app and send `DELETE /api/v1/apps/APP`. This also deletes its secrets, and the next owner starts with empty [persistent data](docs/runtime-model.md#persistent-data).

Every repository has its own webhook secret, shown in the admin console and by the API:

```sh
curl -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" \
  "https://$FORGE_BASE_DOMAIN/api/v1/repos/OWNER/REPO/webhook-secret"
```

Organization-wide webhooks do not work, because they use one secret for all repositories. A push only deploys the newest commit of its branch, and a repeated delivery does nothing unless the first one failed.

### Private Repositories

Forge stores private repository credentials encrypted at rest. Public repositories clone without credentials. Private repositories can use either a repo-level credential for one allowed `owner/repo`, or an owner-level credential for every allowed repository under that owner/org.

Register a repo-level credential:

```sh
curl -X PUT "https://$FORGE_BASE_DOMAIN/api/v1/repos/OWNER/REPO/credential" \
  -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"token":"github_pat_..."}'
```

Register an owner-level credential:

```sh
curl -X PUT "https://$FORGE_BASE_DOMAIN/api/v1/repos/OWNER/credential" \
  -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"token":"github_pat_..."}'
```

Credential lookup is `owner/repo` first, then `owner`, then unauthenticated clone. Existing repo-level credentials continue to work and override owner-level credentials.

With `FORGE_COMMIT_STATUS=true` (`forge_commit_status` in Ansible), GitHub shows on each commit whether its deployment is in progress, runs or failed. This uses the same credential, which then needs write access to "Commit statuses" beside read access to "Contents". Repositories without a credential, also public ones, get no status. The reason of a failure is not sent, because it can quote the output of the app. An error at GitHub never affects a deployment.

The clean `https://github.com/OWNER/REPO.git` URL remains in deployments and task payloads. Agents request the credential only when they need to clone/fetch the assigned task, and the token is passed to `git` through `GIT_ASKPASS`, not through command arguments.

The `admin` subdomain is reserved. To deploy the bundled admin console at `admin.$FORGE_BASE_DOMAIN`, set `FORGE_ADMIN_APP_REPO` to the console app repository and deploy an app whose `forge.yaml` uses `name: admin`.

---

## Design decisions

| Decision | Choice | Rejected | Reason |
|---|---|---|---|
| Control plane language | Go | Python, Rust | Native concurrency, single static binary, straightforward SSE and long-poll handling |
| Agent language | C11 | Go, Rust | Direct access to Linux process, cgroup, namespace, and `/proc` interfaces without a runtime |
| JSON parser in agent | Custom recursive-descent (`json_parser.c`) | cJSON, jsmn | No external dependency; correct typed tree with surrogate pair handling and truncation detection |
| State store | SQLite WAL | PostgreSQL, etcd | No external database; WAL mode gives concurrent reads with serialised writes; task claiming uses transactions for correctness |
| Secret storage | AES-256-GCM in SQLite | External vault, env files | Encryption at rest with AAD binding; no additional service dependency |
| Reverse proxy | Caddy | nginx | JSON Admin API for dynamic config without reload; built-in ACME/On-Demand TLS |
| Isolation model | cgroups v2 + Linux namespaces | Docker, containerd | No daemon dependency; exercises Linux primitives directly; no unisolated fallback |
| Infrastructure | Terraform (AWS + OCI) + Ansible | Docker Compose, k8s | Reproducible cloud infrastructure with clear separation between provisioning and configuration |
| Updates | Start the new version, switch the route, then stop the old one | Stop first, then start | If the new version fails, the old one never stopped serving |
| Crashed app | The launcher starts it again from the same tree | A new build each time | Back in seconds instead of after a build; the control plane still takes over when that does not help |
| Rollback | New deployment of an earlier commit | Keep old processes or build artifacts | Uses the same path as every deployment; costs a rebuild |

---

## Repository layout

```
Forge/
├── agent/src/
│   ├── forge_agent.c       # C11 worker agent
│   └── json_parser.c/h     # custom JSON parser
├── cmd/forge-exporter/
│   └── main.go             # Prometheus exporter (Unix socket -> HTTP)
├── control-plane/
│   ├── cmd/forge-control-plane/main.go
│   └── internal/
│       ├── config/         # env-var loader + validation
│       ├── forgeyaml/      # forge.yaml parser + validator
│       ├── proxy/          # Caddy Admin API client
│       ├── server/         # HTTP handlers, scheduler, SSE hub
│       ├── store/          # SQLite store + schema
│       └── vault/          # AES-256-GCM encryption
├── launcher/               # Rust launcher that isolates builds and apps + systemd unit
├── tests/
│   ├── ansible/            # playbook on two disposable machines, alert rules
│   ├── console/            # admin console tests
│   └── container/          # isolation, lifecycle and e2e tests with real units
├── examples/
│   ├── forge-admin/        # Python stdlib admin console for Forge
│   ├── release-board/      # Python/FastAPI status page
│   ├── mission-control/    # Python deployment dashboard
│   ├── signal-hub/         # Go operations console
│   └── smoke-app/          # smallest app, for a first deployment
├── infra/
│   ├── ansible/            # playbook, templates, backup job, vault example
│   └── terraform/
│       ├── aws/            # VPC, subnets, EC2, Route53, security groups
│       └── oci/            # VCN, subnets, compute, NAT gateway
├── observability/
│   ├── alerts.yml          # Prometheus alert rules
│   ├── alertmanager.yml    # Alertmanager routing
│   └── grafana/            # dashboard + datasource provisioning
├── CHANGELOG.md
├── docs/
│   ├── adr/forge-launcher.md   # why and how apps are isolated
│   ├── aws-deploy.md
│   ├── github-actions-setup.md # secrets and variables of the workflows
│   ├── oci-deploy.md
│   ├── operations.md           # state, host keys, backups, restore
│   ├── runtime-model.md
│   ├── slo.md
│   ├── testing.md
│   └── runbooks/
│       ├── deployment-failure.md
│       └── node-failure.md
└── scripts/
    ├── e2e-local.sh        # end-to-end local test harness
    ├── check-local.sh      # build + unit + race tests
    └── check-iac.sh        # terraform fmt/validate + ansible syntax
```

---

## Contributing

Contributions are welcome. Forge has automated checks for the Go control plane, the C agent, the Rust launcher, infrastructure, shell scripts, security scans, example `forge.yaml` files, and local smoke coverage.

### Automated Checks

- Go vet, lint, tests, race detector, coverage, and vulnerability checks.
- C strict compilation and `cppcheck`.
- Rust format, Clippy and tests.
- Admin console tests.
- Container tests of isolation, lifecycle, builds, protocol, state and backups with the real systemd units.
- The Ansible playbook against two disposable machines, and tests of the alert rules.
- Terraform format/validate and Ansible lint.
- Shell script linting.
- `forge.yaml` example validation.
- Security scanning with gosec, Trivy, and CodeQL.

### Templates

- [Bug reports](https://github.com/nelsonramosua/Forge/issues/new?template=bug_report.yml)
- [Feature requests](https://github.com/nelsonramosua/Forge/issues/new?template=feature_request.yml)
- [Security issues](https://github.com/nelsonramosua/Forge/issues/new?template=security.yml)
- [Pull requests](https://github.com/nelsonramosua/Forge/pulls)

For detailed guidelines, see [CONTRIBUTING.md](.github/CONTRIBUTING.md).

For the GitHub Actions secrets and variables required by deploy and drift-check
workflows, see [docs/github-actions-setup.md](docs/github-actions-setup.md).
For exploitable vulnerabilities, use [private vulnerability reporting](https://github.com/nelsonramosua/Forge/security/advisories/new) instead of opening a public issue.

## License

This project is licensed under the MIT License. See [LICENSE](LICENSE) for details.

## Author

**Nelson Ramos**

- GitHub: [@nelsonramosua](https://github.com/nelsonramosua)
- LinkedIn: [Nelson Ramos](https://www.linkedin.com/in/nelsonrocharamos/)

## Acknowledgments

- The Go, Caddy, SQLite, Terraform, Ansible, Prometheus, and Grafana projects.
- The Linux systems community for the primitives Forge builds on: processes, cgroups, namespaces, sockets, and `/proc`.
- All (eventual) contributors, testers, and early operators.

---

*For questions, suggestions, or bugs, please open an [issue](https://github.com/nelsonramosua/Forge/issues).*
