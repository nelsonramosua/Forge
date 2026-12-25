# GitHub Actions setup

Forge's GitHub Actions workflows read repository secrets and variables to deploy the control plane, run drift checks, and manage Terraform and Ansible state.

Set these in the repository at **Settings > Secrets and variables > Actions**. Use repository **secrets** for values that must stay private, and repository **variables** for non-secret values such as the AWS region. Never commit real IPs, tokens, keys, account IDs, or passwords.

These workflows only support AWS. A push to `main` with green CI starts a deploy; without servers, disable the workflow first: `gh workflow disable deploy.yml`.

## Deploy workflow

These values are used by `.github/workflows/deploy.yml`.

| Name | Type | Purpose | Example |
| --- | --- | --- | --- |
| `AWS_DEPLOY_ROLE_ARN` | Secret | IAM role GitHub Actions assumes with OIDC for temporary SSH ingress and AWS lookups. | `arn:aws:iam::123456789012:role/forge-deploy` |
| `AWS_REGION` | Variable | AWS region used for ingress and instance lookups. Defaults to `eu-west-1`. | `eu-west-1` |
| `FORGE_CONTROL_PLANE_IP` | Secret | Public IP of the control-plane EC2 instance. | `198.51.100.10` |
| `FORGE_CONTROL_PLANE_PRIVATE_IP` | Secret | Private VPC IP of the control plane. | `10.0.0.10` |
| `FORGE_CONTROL_PLANE_SECURITY_GROUP_ID` | Secret, optional | Security group used to open temporary SSH ingress from the runner. Found through the IP addresses when unset. | `sg-0123456789abcdef0` |
| `FORGE_WORKER_IP` | Secret | Worker private IP reachable through the control plane. | `10.0.1.10` |
| `FORGE_BASE_DOMAIN` | Secret | Base domain used for app subdomains and deploy verification. | `forge.example.com` |
| `FORGE_SSH_PRIVATE_KEY` | Secret | OpenSSH private key matching the EC2 key pair authorized for the `ubuntu` user. | `-----BEGIN OPENSSH PRIVATE KEY-----...` |
| `FORGE_SSH_KNOWN_HOSTS` | Secret | Host keys of both machines; the workflow connects to no others. See [operations.md](operations.md#host-keys). | `198.51.100.10 ssh-ed25519 AAAA...` |
| `FORGE_DATA_DEVICE` | Variable | Disk of the database: `terraform output -raw data_device`, or `none` to keep it on the root disk. | `/dev/disk/by-id/...` |
| `ANSIBLE_VAULT_PASSWORD` | Secret | Password used to decrypt Forge's Ansible vault. | `use-a-long-random-value` |
| `FORGE_MASTER_KEY` | Secret | 32-byte AES-256-GCM key for encrypted secret storage. | `openssl rand -base64 32` output |
| `FORGE_AGENT_TOKEN` | Secret | Token of the worker. The workflow deploys one worker; use Ansible directly for more, each with its own token. | `openssl rand -hex 32` output |
| `FORGE_ADMIN_TOKEN` | Secret | Token for admin API endpoints. | `openssl rand -hex 32` output |
| `FORGE_GITHUB_WEBHOOK_SECRET` | Secret | Key from which the webhook secret of each repository is derived. Never enter it in GitHub webhooks; get theirs from the admin console or the API. | `openssl rand -hex 32` output |
| `FORGE_ALLOWED_REPOS` | Secret | Comma-separated startup `owner/repo` allowlist. | `your-user/your-repo,another-user/app` |
| `GRAFANA_ADMIN_PASSWORD` | Secret | Grafana admin password written by Ansible. | `use-a-long-random-value` |
| `CLOUDFLARE_API_TOKEN` | Secret, optional | Cloudflare API token for DNS-01 TLS automation. Only needed when using that automation path. | `redacted-token` |

Set one of these, or the playbook refuses to run:

| Name | Type | Purpose | Example |
| --- | --- | --- | --- |
| `FORGE_ALERT_WEBHOOK_URL` | Secret | Receiver of Alertmanager's webhook JSON. | `https://alerts.example.com/forge` |
| `FORGE_ALERTS_DISABLED` | Variable | Deploys without alerts. | `true` |

## Drift check workflow

These values are used by `.github/workflows/drift-check.yml`.

| Name | Type | Purpose | Example |
| --- | --- | --- | --- |
| `AWS_DRIFT_ROLE_ARN` | Secret | IAM role GitHub Actions assumes with OIDC for Terraform drift detection. | `arn:aws:iam::123456789012:role/forge-drift` |
| `AWS_ACCESS_KEY_ID` | Secret, legacy | Access key fallback when `AWS_DRIFT_ROLE_ARN` is not configured. | `AKIA...` |
| `AWS_SECRET_ACCESS_KEY` | Secret, legacy | Secret access key fallback when `AWS_DRIFT_ROLE_ARN` is not configured. | `redacted` |
| `AWS_REGION` | Variable | AWS region used by Terraform and AWS CLI calls. Falls back to a secret of the same name, then `eu-west-1`. | `eu-west-1` |
| `FORGE_ADMIN_CIDR` | Secret | Narrow IPv4 CIDR allowed to reach the control-plane admin surface. | `203.0.113.42/32` |
| `FORGE_BASE_DOMAIN` | Secret | Base domain written into the drift-check Terraform variables. | `forge.example.com` |
| `FORGE_SSH_PUBLIC_KEY` | Secret | OpenSSH public key written into the EC2 user data. | `ssh-ed25519 AAAA...` |
| `FORGE_EXTRA_TFVARS` | Variable, optional | Every other value of your `terraform.tfvars` that differs from the defaults, such as instance types. | `worker_instance_type = "t3.small"` |

The check reports nothing useful until the Terraform state is in S3, see [operations.md](operations.md#terraform-state).

## Automatic

`GITHUB_TOKEN` is provided automatically by GitHub Actions. It is used by workflow maintenance jobs and does not need to be configured as a repository secret.

## Notes

- Keep `FORGE_ADMIN_CIDR` narrow. Forge rejects `0.0.0.0/0` in Terraform.
- Use OIDC role assumptions instead of long-lived AWS access keys when possible.
- Rotate the SSH private key and all runtime tokens whenever they may have leaked.
