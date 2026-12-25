# Operations

How to set up the parts of a Forge installation that Terraform and Ansible cannot decide alone, and how to recover its data.

## Terraform state

The AWS stack keeps its state in S3. Create a private, versioned bucket and a DynamoDB table with the string key `LockID`, copy `backend.hcl.example` to `backend.hcl`, fill in the names and run:

```sh
terraform -chdir=infra/terraform/aws init -backend-config=backend.hcl
```

If a local `terraform.tfstate` exists, add `-migrate-state`. The drift check in GitHub Actions uses the bucket `forge-terraform-state-ACCOUNT_ID` and the table `terraform-locks`, and reports nothing useful until the state is there. The OCI stack still uses local state: back that file up.

The drift check compares against the default variables. Put every other value of your `terraform.tfvars`, such as instance types, in the repository variable `FORGE_EXTRA_TFVARS`.

## Machine images

A newer Ubuntu image does not replace a machine. Install updates on the machine itself. The control plane and its data volume are protected with `prevent_destroy`; to remove them on purpose, delete that line first.

Workers need Linux 6.5 or newer, and the playbook stops if theirs is older.

## Host keys

GitHub Actions connects only to machines whose keys are in the secret `FORGE_SSH_KNOWN_HOSTS`. Create it from a machine that already trusts them, after comparing the fingerprints with the ones in the console output of each instance:

```sh
ssh-keygen -F CONTROL_PLANE_PUBLIC_IP | grep -v '^#'
ssh-keygen -F WORKER_PRIVATE_IP | grep -v '^#'
```

Paste both outputs into the secret. Update it when a machine is replaced.

## Settings of the deploy workflow

All secrets and variables are listed in [github-actions-setup.md](github-actions-setup.md).

When you run Ansible yourself, `forge_data_device` comes from the generated inventory and the receiver from `vault_forge_alert_webhook_url`.

Ansible deploys the last commit of your checkout. Changes that are not committed are not deployed.

## Monitoring

Prometheus and Alertmanager listen only on loopback. Open them through SSH:

```sh
ssh -L 9090:127.0.0.1:9090 -L 9093:127.0.0.1:9093 ubuntu@CONTROL_PLANE_PUBLIC_IP
```

## Domains

Every app has the address `APP.BASE_DOMAIN`. To lead another domain to it as well:

1. Run `forge domains add APP www.example.org`. The app has to exist, and a domain leads to one app only.
2. At your DNS provider, point the domain at the control plane: a CNAME to `APP.BASE_DOMAIN`, or an A record with its public IP for a name like `example.org`, which cannot have a CNAME.

Caddy gets the certificate at the first visit, but only while the app runs. `forge domains rm APP www.example.org` takes the domain away again, and releasing the app frees its domains.

- Only an operator can add a domain. It is not part of `forge.yaml`, because a repository could then claim the domain of another app.
- With `forge_caddy_dns_cloudflare_enabled`, Caddy proves the ownership of every domain through Cloudflare. The API token then needs access to the zone of each domain that you add.
- Remove a domain here before you give up its DNS record or let it expire.

## Backups

`forge-backup.timer` copies the database to `/var/backups/forge` every day and keeps the copies for 14 days. The playbook also takes a copy before it installs a different control plane. Each copy is checked before it gets its name, and the alert `ForgeBackupMissing` fires when the last one is older than 36 hours.

The copies are on the root disk and the database is on the data volume, so losing one disk does not lose both. Losing the machine and its volumes does. To keep copies elsewhere, create a bucket and credentials that can only add files, and extend the job with `systemctl edit forge-backup.service`:

```ini
[Service]
EnvironmentFile=/etc/forge/backup-upload.env
ExecStartPost=/usr/bin/aws s3 sync /var/backups/forge s3://YOUR_BUCKET/forge
```

A copy is useless without `vault_forge_master_key`, which decrypts the app secrets in it. Keep that key in another place.

## Data of apps

The [persistent data](runtime-model.md#persistent-data) of an app is on one worker, in `/var/lib/forge-data/APP/NUMBER`. `forge data APP` shows both. The backup of the database does not include it.

Do not run other tools as root inside these directories, not even `cp` or `sqlite3`. The app can leave links there that lead to any file of the worker.

**Backups:** `forge-data-backup.timer` archives every app on the worker each day in `/var/backups/forge-data/APP/NUMBER-DATE.tar.gz`. To do it now, run `sudo systemctl start forge-data-backup`.

- A running app is paused while its files are copied: 0.2 to 2 seconds for 200 MiB in `tests/container/data_backup.py`, depending on how busy the disk was. The copy looks like the disk after a power cut, which SQLite and other databases recover from by themselves.
- An app that would need a pause of more than 5 seconds gets no backup, and the alert `ForgeDataBackupFailing` fires. Stop such an app before you run the job, or allow longer pauses with `FORGE_DATA_BACKUP_PAUSE` in `systemctl edit forge-data-backup.service`. Pauses of more than about 10 seconds can fail its health checks.
- Archives are kept for 7 days (`FORGE_DATA_BACKUP_DAYS`), and the newest one of each directory always. There are fewer of an app whose archives would take more than a quarter of the disk, and a tenth of the disk always stays free.
- A copy during which a version started is thrown away and made again. After three attempts the app gets no backup that day.
- **They are on the worker itself**, so they do not help when the machine is lost. Send them elsewhere as for the database, but with `ExecStopPost=`. It also runs when one app could not be archived; `ExecStartPost=` would then skip all of them.

**Restore:** stop the app, then replace the whole directory and retry the app:

```sh
sudo mv -T /var/lib/forge-data/APP/NUMBER /var/lib/forge-data/APP/NUMBER.replaced
sudo tar --numeric-owner -C /var/lib/forge-data -xzf /var/backups/forge-data/APP/NUMBER-DATE.tar.gz
```

**When the worker is gone:** remove it from the registry, stop the waiting deployment, run `forge data forget APP` and deploy again. The app starts with empty data on another worker. To bring back a backup, stop the app, look up its new number with `forge data APP`, and put the old directory in the place of the new one on that worker. `OWNER` is 2,000,000,000 plus the new number:

```sh
sudo install -d -m 0700 /root/restore
sudo tar --numeric-owner -C /root/restore -xzf NUMBER-DATE.tar.gz
sudo chown -hR OWNER:OWNER /root/restore/APP/OLD_NUMBER
sudo mv -T /var/lib/forge-data/APP/NEW_NUMBER /var/lib/forge-data/APP/NEW_NUMBER.replaced
sudo mv -T /root/restore/APP/OLD_NUMBER /var/lib/forge-data/APP/NEW_NUMBER
```

**Free the space:** Forge leaves the files of forgotten data and released apps where they are. Compare the number with `forge data APP` before you delete a directory.

If the directory of an app that had data is missing, for example because a disk is not mounted, the app does not start.

## Upgrade

Back up first. Then upgrade the control plane before the workers; a new control plane works with workers of the previous release:

```sh
ansible-playbook -i infra/ansible/inventory.ini infra/ansible/playbook.yml --limit control_plane
ansible-playbook -i infra/ansible/inventory.ini infra/ansible/playbook.yml --limit forge-worker-1
```

Upgrading the control plane does not touch running apps. Upgrading a worker restarts its launcher, which stops its apps; the control plane builds and starts them again. This took 66 seconds for one small app in `tests/container/upgrade.py`, which upgrades from v3.0.0. With several workers, upgrade one at a time. From v2.0.0, upgrade to v3.0.0 first. There is no upgrade path from v1.0.0.

Use `data: true` only after all workers are upgraded. A worker of an earlier release ignores it and starts the app without its data directory. If that happened, the app does not start after the upgrade, because its data is missing; stop it, run `forge data forget APP` and deploy again.

## Restore

Deployments made after the backup are unknown to the restored database, and their numbers are used again. The workers therefore have to start empty.

1. On the control plane, stop it: `sudo systemctl stop forge-control-plane`
2. On every worker, stop all apps and remove their files:

   ```sh
   sudo systemctl stop forge-agent forge-launcher
   sudo sh -c 'rm -rf /var/lib/forge-apps/*'
   ```

3. On the control plane, replace the database and start it. The two extra files belong to the old database:

   ```sh
   sudo -i
   cd /var/lib/forge
   mkdir -p /root/replaced && mv forge.db* /root/replaced/
   gunzip -c /var/backups/forge/forge-DATE.db.gz > forge.db
   chown forge:forge forge.db && chmod 600 forge.db
   systemctl start forge-control-plane
   ```

4. On every worker: `sudo systemctl start forge-launcher forge-agent`

Do not remove `/var/lib/forge-data`: it holds the only copy of the data of the apps. The restored database also restores which directory belongs to which app: an app that got its data after the backup starts with a new, empty one, and an app whose data was forgotten after the backup gets the old one back. Compare `forge data APP` with the directories on the workers before you use the apps again.

The control plane notices that the apps of the backup do not answer, and builds and starts them again. This took two minutes for one small app in `tests/container/backup.py`, which follows these steps. Push again to deploy versions that are newer than the backup.
