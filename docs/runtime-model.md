# Forge Runtime Model

Forge separates platform dependencies from application dependencies.

## Current Model

Workers install a small baseline toolchain with Ansible:

- `git`, `make`, `gcc` and a pinned Rust toolchain for Forge itself. The control plane embeds a pure-Go SQLite driver; `sqlite3` is installed by Ansible only as an operational/debugging CLI.
- `python3`, `python3-venv`, and `python3-pip` for Python demo/runtime support.
- Go tooling while Forge binaries are built directly on the host.

Application dependencies should be installed by the app's own `forge.yaml` inside the deployment workdir. For Python, prefer a virtualenv:

```yaml
build:
  commands:
    - python3 -m venv .venv
    - . .venv/bin/activate && python -m pip install -r requirements.txt
run:
  command: . .venv/bin/activate && uvicorn app:app --host 0.0.0.0 --port $PORT
```

`forge.yaml` is parsed with `gopkg.in/yaml.v3` and unknown fields are rejected, so configuration mistakes fail before any build command runs.

Do not add every application package to the Forge Ansible playbook. The playbook should install runtime managers and safe baseline tools, not each app's libraries.

The agent runs as the unprivileged `forge` user. Each app and its build run under a UID of their own. Build and run commands still execute shell defined by the application repository, so only repositories in the effective allowlist should be allowed to trigger deployments. The effective allowlist is the startup `FORGE_ALLOWED_REPOS` set plus admin-managed repositories stored in the control-plane database.
The systemd units deny access to common instance metadata addresses, so neither builds nor apps can read cloud metadata from the worker.

## App isolation

`forge-launcher` starts every app and every build command with its own UID, cgroup and PID, mount, IPC, UTS and network namespaces. What that means for an app:

- It can write to its checkout, `$HOME`, `/tmp` and `/dev/shm`. `/tmp` starts empty; everything else is read-only.
- Its environment holds `PATH`, `LANG`, `HOME`, `PORT` and the variables listed under `env`, nothing else.
- Going over `resources.memory` kills the whole app, because swap is not available. `resources.cpu` is a hard limit, and an app can have at most 512 processes and threads.
- `HOME` and the checkout keep the same path during build and runtime, so virtualenvs keep working. A retry starts from an empty tree, and `stop` deletes it: keep files that matter in [persistent data](#persistent-data).
- Builds get the same limits as the app, except for 2048 processes and threads. A compiler often needs more memory than the program: `go build` was killed at 128M and worked at 512M for `examples/signal-hub`. All commands of a build share 30 minutes by default.
- An app that is stopped or replaced by a new version gets `SIGTERM`, in every process, and has 10 seconds to finish open requests and close its files. After that it is killed. The app has to handle the signal for that: many servers do, such as gunicorn, but a plain Go, Node.js or Python program ends at once unless it asks for something else.
- An app that exits, for whatever reason, is started again from the same checkout, after a second at first and then after longer waits. After four times without 10 minutes of stable running in between it is built again. The log says when and why.
- `/tmp` of a build is kept on disk until the deployment is stopped and is shared by its commands. `/tmp` of an app counts towards its memory limit.
- It has a network of its own. Listen on `0.0.0.0:$PORT`: an app that listens only on `127.0.0.1` fails its health check. No other port can be reached from outside.
- It can open connections to the internet and the private network over IPv4, but not to other apps on the worker or to the worker itself. Call another app through its public address.

If isolation is unavailable the deployment fails; it never runs unprotected. The reasons are in the ADRs on [the launcher](adr/forge-launcher.md) and [the network](adr/app-network.md).

The control plane also serves a public landing page and `/api/v1/status`, stores encrypted repo credentials at repo or owner/org scope, and reserves the `admin` subdomain for the bundled Forge admin console when `FORGE_ADMIN_APP_REPO` is configured. Credential lookup tries `owner/repo` first, then `owner`, then unauthenticated clone for public repositories.

## Persistent data

With `data: true` in `forge.yaml`, an app gets a directory that outlives its deployments. `DATA_DIR` holds its path, `/var/lib/forge-data`, which never changes.

- **It stays on one worker.** The first version with data chooses the worker, and every later one runs there. If that worker is offline, the app waits, and the reason is shown.
- **Two versions can use it at once.** During an update the old version runs until the new one is healthy. SQLite in WAL mode handles this. An app that needs its files for itself must take a lock and wait, or be stopped before each update.
- **A rollback does not undo changes to the data.** The older version finds what the newer one wrote.
- **Builds cannot see it.** Change the schema of a database when the app starts, not in a build command.
- **Forge never deletes it** and does not limit its size. A full disk affects every app on the worker.
- **It is backed up every day** on the same worker. A running app is paused for a moment while its files are copied. See [Data of apps](operations.md#data-of-apps).

## Ports

Apps should bind to `$PORT`. Forge allocates a unique host port per deployment from `FORGE_APP_PORT_START..FORGE_APP_PORT_END` and injects it into the run environment.

The `run.port` value in `forge.yaml` is kept as a manifest/default port, but the platform may assign a different host port to avoid collisions with other apps.

When a host port is already bound on the worker, Forge probes that address before assigning it and picks the next free port instead. This keeps port allocation aligned with the actual worker host state.

Default range:

```text
20000-39999
```

## Recommended Evolution

For real multi-language use, Forge should probably move toward one of these models:

1. Runtime profiles: worker groups labeled `python`, `node`, `go`, `java`, etc., each with its own baseline packages.
2. Buildpacks: detect app language and build an isolated app directory with a standardized launch command.
3. Containers: build or pull OCI images, so that each app brings its own system packages.

Containers are the clean long-term answer, because apps still share the system packages of the worker. Until then, use per-app environments such as Python virtualenvs, Node `node_modules`, Go module build outputs, or Java build artifacts inside the deployment workdir.
