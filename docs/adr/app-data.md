# ADR: persistent data for apps

Status: accepted. Extends [forge-launcher.md](forge-launcher.md).

Evidence labels: **[M]** measured by `tests/container/data.py`, `data_backup.py` or `two_workers.py` in Ubuntu 22.04 containers; **[T]** covered by a unit test; **[I]** inferred from code or documentation.

## Problem

Every deployment starts from an empty tree and `stop` deletes it, so an app cannot keep a file. Even an app with a small SQLite database needs a database server elsewhere.

## Decision

An app with `data: true` gets one directory, its volume, on one worker. The app always sees it at `/var/lib/forge-data`, named by `DATA_DIR`.

### Place
- On the worker a volume is `/var/lib/forge-data/APP/NUMBER`, outside the deployment trees, so nothing that removes a tree can reach it. The parents belong to root.
- An app with data has its own volume mounted over the data root, with `nosuid` and `nodev`. Every other app, and every build, has an empty directory there that it cannot enter **[M]**.

### Owner
Every deployment has its own UID, but an old and a new version have to use the same files at once. An app with data therefore runs, and is built, under the UID of the volume: 2,000,000,000 + number. Its versions still have separate PID, mount and network namespaces and cgroups.

### Worker
- The control plane stores the volume number and the worker in `app_data`. The worker is set in the transaction that assigns the first deployment with data, and never changes **[T]**. Setting it only once a version has served would let two versions that start together use two workers.
- Later versions go only to that worker. While it is offline they stay `pending` with a reason **[M]**. The scheduler never chooses to lose data.

### Loss
- The launcher creates a directory only while no version with the volume has served. Otherwise a missing one fails the start **[M]**: a disk that is not mounted must not look like a new app.
- Nothing in Forge deletes a volume. `forge data forget` and releasing a name only remove the row, so the next version gets another number and an empty directory **[M]**. An operator frees the space.
- Numbers are random. After a restore, a counter would hand out numbers that workers already have, possibly to another repository.

### Backup
A daily job on the worker archives every volume. It freezes the cgroups of the app while it copies, so the files are from one moment, as after a power cut **[M]**. Copying a running database without that gives a damaged copy, and asking each app to help would leave out most of them. `tar` runs with the UID of the volume and without privileges, because the files are hostile. A pause has a limit of 5 seconds, also when `tar` hangs, and a killed job ends its pauses **[M]**. The launcher changes the time of the parent directory, which belongs to root, whenever it starts a version with the volume. The job compares it and repeats a copy during which a version started, however briefly **[M]**.

## Alternatives
- **Idmapped mounts**, which keep a UID per deployment: need a user namespace per app and several more privileged system calls, and do not work on every filesystem. Two versions of one app are not worth separating from each other when they share their data.
- **Changing the owner at each update:** takes the files away from the version that still serves.
- **A shared group:** fails as soon as an app creates a file with mode `0600`.
- **Stopping the old version first:** every update would interrupt the app, also for the many apps that can share.
- **Network storage:** needs a service to run and pay for, and SQLite locks are unreliable on it.

## Remaining risks
- A volume has no size limit, as deployment trees have none. One app can fill the disk of its worker. An alert fires below 15 percent of free space, and builds are refused below 5.
- Backups stay on the worker unless the operator sends them elsewhere. An app whose data takes longer than the limit to copy is only backed up while it is stopped.
- The files in a volume belong to hostile code. A tool that root runs inside one may follow a link to any file of the worker, so the documented steps only move, archive and unpack whole directories.
- A compromised agent can ask the launcher to mount the volume of any app on its worker. It can already read their secrets.
