# ADR: isolate builds and apps with `forge-launcher`

Status: accepted. Scope: builds, runtime apps, clean child environments, tree handling. Not in scope: Ansible, release packaging, migration of existing apps.

Evidence labels: **[M]** measured in an Ubuntu 22.04 container (systemd 249, cgroup v2, WSL2 kernel 6.18); **[I]** inferred from code or documentation.

## Problem

Apps run as children of `forge-agent` with its UID, namespaces and environment. An app reads the agent token and another app's secrets and files, writes to its tree and signals it **[M]**. A build leaves a git hook, `~/.gitconfig` or `~/.profile` that later runs with the token **[M]**. No CPU or memory limit applies, because the agent cannot write to cgroupfs and ignores the error **[M]**.

## Decision

`forge-launcher` is a single-threaded Rust service (crate `nix`, with `libc` where it has no wrapper) that runs as root with a reduced capability set. It alone creates deployment directories, changes ownership, creates cgroups and starts builds and apps. The agent keeps git, health checks and all control-plane traffic. Any failed step fails the task; there is no unisolated fallback.

### Requests
- Unix `SOCK_SEQPACKET` socket, `root:forge` `0660`. One bounded JSON message per request, unknown fields rejected. Operations: `prepare`, `handoff`, `build`, `run`, `keep`, `status`, `logs`, `stop`.
- Requests carry an app name, a numeric deployment ID, a SHA, a command, limits and environment, never a path. The launcher builds every path itself.
- **A matching UID is not enough:** a process in a user namespace can also appear as `forge`. The launcher takes `SO_PEERCRED` plus `SO_PEERPIDFD` and requires the peer's `uid_map` to be the initial user namespace. The agent user was accepted, the same user in another user namespace rejected, and builds and apps could not open the socket **[M]**.
- The agent opens one connection per request and marks every descriptor close-on-exec. An inherited launcher connection would bypass the peer check.
- **Minimum kernel: 6.5** (first with `SO_PEERPIDFD`, which removes the PID-reuse race). Older kernels: the launcher exits with a clear error.

### UIDs and files
- UID = 1,000,000,000 + deployment ID **[M]**. It is unique, never reused and needs no registry; an app with [persistent data](app-data.md) uses the UID of its data instead; IDs outside the range are refused.
- Layout under `/var/lib/forge-apps`, whose parents only root can write to (`/var/lib/forge-agent` belongs to the agent), with the same path during build and runtime so virtualenvs keep working:

| Path | Owner during checkout | Owner afterwards |
|---|---|---|
| `apps/<name>/<id>/` | root | root |
| `<id>/src`, `<id>/home`, `<id>/tmp` | `forge` | app UID, `0700` |
| `<id>/revision` (commit SHA) | root, `0600` | root, `0600` |

- `prepare` stops anything left from that deployment, deletes its tree and creates a new one, so a retry never reuses a tree. The agent then clones, checks out and calls `handoff` before the first build command, so code from the repository never runs as `forge` and git never runs on a tree a build has touched.
- `handoff` walks by directory descriptor without following symlinks. It checks **before any `chown`** that all hard links of a file are inside these directories and refuses otherwise: a link to an outside file did change that file's owner in the prototype **[M]**.
- `prepare`, `handoff` and removal run in a helper process, so a huge or hostile tree cannot stall or crash the launcher. Trees deeper than 200 directories or with more than 2 million entries are refused; removal works at any depth **[M]**.
- `run` compares the requested SHA with `revision` and fails if it is missing or different. This proves which commit was checked out, not that the build left the sources unmodified.
- `stop` deletes the tree after the processes are gone. Rollback already creates a new deployment and rebuilds **[I]**.

### Environments
Each child gets an explicit allowlist: git (`PATH`, `LANG`, `HOME`, askpass variables, with global and system git config disabled), build (`PATH`, `LANG`, `HOME=<id>/home`, no secrets), runtime (the same plus `PORT` and the app's declared secrets).

### Isolation of an app or build command
- Own PID, mount, IPC and UTS namespaces; no capabilities, `no_new_privs`, empty supplementary groups. No user namespace: distinct host UIDs already separate the apps.
- New `/proc` and message queues, private `/tmp` and `/dev/shm`, own session keyring, read-only system, and only its own directory visible under `apps/` **[M]**.
- Cgroup per app: `memory.max`, `memory.swap.max=0`, `memory.oom.group=1`, `cpu.max`, `pids.max` (512, builds 2048). Without the swap limit an app would spill into the workers' swapfile. An app over its limit was killed while the other kept running, throttled at `20000 100000` **[M]**.
- **Network:** a namespace of its own, added later. See [app-network.md](app-network.md), which also adds the capability `NET_ADMIN`.
- **Metadata:** app cgroups live in the launcher unit's delegated subtree, so its `IPAddressDeny` covers them. The endpoint answered outside the unit and not from an app **[M]**.

### Lifecycle
- The app is a direct child of the launcher, behind a minimal PID 1 that reaps orphans; when the app exits, the kernel kills the rest of its PID namespace. The launcher waits on a pidfd and logs the exit status. The agent asks for `status` around each health probe: today a dead app is reported healthy if another process answers on its port **[M]**. If the checks fail, the agent calls `stop`, so no process is left behind.
- **Logs:** the launcher always drains app output into a 64 KiB ring per app, dropping the oldest data, and the agent polls `logs`. An app never blocks on output. Today a hung control plane freezes apps that log, because the agent stops reading their pipe **[M]**. Handing the pipe to the agent was rejected for the same reason.
- **Builds:** each command is a separate process tree with the app's limits. All commands share one deadline (default 30 minutes), which the launcher enforces with `cgroup.kill`, also after an agent crash **[M]**. Build output is never dropped; the build waits instead **[M]**. A build gets a `/tmp` on disk, because tmpfs would count towards its memory limit.
- **Stop:** the launcher writes to a pipe that PID 1 of the app watches. PID 1 sends SIGTERM to all processes of its namespace and waits for all of them, because the shell around an app ends before the app. After 10 s, or once PID 1 has ended, the launcher uses `cgroup.kill`, waits for `populated 0` and reports success. It serves other requests meanwhile **[M]**. Builds are killed at once.
- **An app ends by itself:** once the agent has sent `keep`, after the health checks, the launcher starts it again from the same tree: after 1, 2, 4 and 8 s, then no more, because the control plane fails an app after three probes. A run of 10 minutes resets this **[M]**, **[T]** for the reset. An app that was back after about 75 s with a new build now takes 2 s **[M]**. The environment, with the secrets of the app, stays in the memory of the launcher for this. PID 1 of an app starts as a copy of that memory, so it executes the launcher again as a clean program before the app starts **[M]**.
- **Agent restarts:** apps keep running, since they belong to the launcher's unit, and the agent resumes polling `logs`. A build in progress is stopped and reported as failed **[M]**.
- **Launcher stops or crashes:** on SIGTERM the launcher stops all apps as above, with the same 10 s; the unit sets `KillMode=mixed`, so that no app gets the signal twice, and `TimeoutStopSec=15`. If the launcher crashes, systemd kills the whole unit cgroup. No process was left after a restart or a SIGKILL **[M]**. The existing health reconciliation then marks the deployments `failed`; its automatic retry rebuilds them **[I]**.

### Privileges
Six capabilities. Removing any one broke the step shown **[M]**:

| Capability | Needed for |
|---|---|
| `SYS_ADMIN` | namespaces and mounts |
| `SETUID`, `SETGID` | switching to the app UID |
| `SETPCAP` | dropping the bounding set |
| `CHOWN` | `prepare`, `handoff`, and taking over directories before deleting them |
| `DAC_OVERRIDE` | deleting trees owned by app UIDs |

`CAP_KILL` is not needed, because `cgroup.kill` works without it and PID 1 of each app sends SIGTERM **[M]**. `SYS_ADMIN` is powerful, so the launcher is trusted code: small, no network, and all input treated as hostile.

**Why not `systemd-run`?** It covers limits and most of the sandbox, but the agent would need permission to start arbitrary system units, which amounts to root. A privileged broker with a narrow request format is needed anyway. It would also still have to do the handoff and SHA check.

## Development and tests
`scripts/e2e-local.sh` runs agent and launcher inside a disposable privileged container. Running apps without root is no longer supported.

## Remaining risks
- Git still runs as `forge` with the agent's access, on content from an allowed repository.
- The launcher is privileged, and a kernel bug reachable from an app would bypass all of this.
