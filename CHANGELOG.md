# Changelog

## v3.1.0

Apps end cleanly, come back quickly after a crash and can have their own domains. This release also fixes a gap in the separation of apps, so upgrade all workers. Follow "Upgrade" in `docs/operations.md`; the apps of a worker stop while it is upgraded.

### Added

- A daily backup of the persistent data of apps on each worker, with the alert `ForgeDataBackupFailing`.
- `forge domains` and the API lead additional domains to an app, with their own certificates.
- The admin console shows the domains of an app and where its data is.
- An app gets `SIGTERM` and 10 seconds before it is killed, so an update no longer cuts off open requests if the app finishes them after the signal. This also applies when the launcher restarts.
- An app that crashes is started again within seconds instead of being built again. The alert `ForgeAppsRestarting` fires when that happens often.
- The alert `ForgeWorkerDiskFull`. A worker with less than 5 percent of free disk space refuses builds.

### Fixed

- If something on a worker reloaded the firewall, apps could reach each other and visitors could not reach them until the launcher restarted. The rules now come back within seconds, also if only some of them were removed.
- The routes of apps went to the wrong server in Caddy if the Caddyfile had another site on a port such as 3000.

## v3.0.0

Every app and build now has a network of its own, and apps can keep data. To upgrade from v2.0.0, follow "Upgrade" in `docs/operations.md`; the playbook prepares the workers.

### Added

- `forge`, a command line for the admin API: deploy, follow logs, stop, roll back, and manage secrets and repositories.
- `data: true` in `forge.yaml` gives an app a directory that outlives its deployments. The app then stays on one worker.
- `FORGE_COMMIT_STATUS=true` shows the state of a deployment on its commit on GitHub.

### Breaking changes

- An app has to listen on `0.0.0.0:$PORT`. One that listens only on `127.0.0.1` fails its health check.
- An app cannot reach other apps on its worker, or the worker itself. It can still use the internet and the private network.
- Apps have no IPv6, and worker addresses in `FORGE_AGENTS_FILE` must be IPv4.
- Workers need `nftables` and `net.ipv4.ip_forward=1`.

### Fixed

- Deeply nested JSON could crash the agent. It also refuses zero characters and numbers that are not JSON.

### Tests

- Unit tests and fuzzing for the parsers of the agent, and container suites for two workers, app networks, persistent data and the upgrade from v2.0.0.

## v2.0.0

Builds and apps now run in isolation, and v1.0.0 has security problems that this release fixes. **Replace v1.0.0 with a new installation: there is no upgrade path.**

### Breaking changes

- Workers need Linux 6.5 or newer, cgroup v2 and systemd. A deployment fails if isolation is not available.
- `forge-launcher` replaces `forge-build-runner`.
- Every worker has its own token and an entry in `FORGE_AGENTS_FILE`, which also sets its address and capacity.
- Every repository has its own webhook secret, shown in the admin console and by the API. `FORGE_GITHUB_WEBHOOK_SECRET` is only the key from which they are derived.
- An app name belongs to the first repository that uses it.
- `stop` deletes the files of the app.
- `forge.yaml` and secrets have size limits, and health timeouts are limited to 10 seconds.
- The metrics `forge_deployments` and `forge_tasks` no longer end in `_total`.
- The playbook needs an alert receiver or `forge_alerts_disabled: true`. The deploy workflow also needs `FORGE_SSH_KNOWN_HOSTS` and `FORGE_DATA_DEVICE`.

### Security

- Each app and its build run under their own UID, with their own cgroup and namespaces. They cannot read the worker's token or the files and secrets of other apps, and memory and CPU limits apply.
- A worker can only act on its own tasks.
- A repository cannot take over the app name, secrets or webhooks of another one.
- App secrets stay encrypted in the database until a worker starts the app.
- The admin console rejects changes that come from other origins.
- GitHub Actions connects only to machines whose host keys it knows.
- Go 1.26.12 and newer dependencies fix known vulnerabilities.

### Reliability

- Workers send heartbeats during builds, and repeat results and output until the control plane accepts them.
- State changes are single transactions. Stopped apps stay stopped, and nothing is left running after a failure or an update.
- The control plane repairs its routes in Caddy.
- The last version that worked is started again if a newer one failed.

### Operations

- The database has its own volume, a daily verified backup and a tested restore procedure.
- A new Ubuntu image no longer replaces the machines.
- Ansible deploys only committed files and restarts only what changed.
- New alerts for routes, apps, failed deployments and backups.

### Known limits

- Tested in x86-64 containers, including the complete playbook, but not on real AWS or OCI machines. On arm64, the isolation, lifecycle and end-to-end tests run, but not the playbook.
- Apps on the same worker share its network and can reach each other's ports.

## v1.0.0

First release.
