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

## Backups

`forge-backup.timer` copies the database to `/var/backups/forge` every day and keeps the copies for 14 days. The playbook also takes a copy before it installs a different control plane. Each copy is checked before it gets its name, and the alert `ForgeBackupMissing` fires when the last one is older than 36 hours.

The copies are on the root disk and the database is on the data volume, so losing one disk does not lose both. Losing the machine and its volumes does. To keep copies elsewhere, create a bucket and credentials that can only add files, and extend the job with `systemctl edit forge-backup.service`:

```ini
[Service]
EnvironmentFile=/etc/forge/backup-upload.env
ExecStartPost=/usr/bin/aws s3 sync /var/backups/forge s3://YOUR_BUCKET/forge
```

A copy is useless without `vault_forge_master_key`, which decrypts the app secrets in it. Keep that key in another place.

## Upgrade

Back up first. Then upgrade the control plane before the workers; a new control plane works with workers of the previous release:

```sh
ansible-playbook -i infra/ansible/inventory.ini infra/ansible/playbook.yml --limit control_plane
ansible-playbook -i infra/ansible/inventory.ini infra/ansible/playbook.yml --limit forge-worker-1
```

Upgrading the control plane does not touch running apps. Upgrading a worker restarts its launcher, which stops its apps; the control plane builds and starts them again. This took 75 seconds for one small app in `tests/container/upgrade.py`, which upgrades from v2.0.0. With several workers, upgrade one at a time. There is no upgrade path from v1.0.0.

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

The control plane notices that the apps of the backup do not answer, and builds and starts them again. This took two minutes for one small app in `tests/container/backup.py`, which follows these steps. Push again to deploy versions that are newer than the backup.
