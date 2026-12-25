# Runbook: Worker Node Failure

## Symptoms

- `ForgeNoOnlineAgents` or `ForgeWorkerDown` alert fires.
- `/metrics` on the control plane reports `forge_agents_online 0`.
- Pending deployments remain in `pending` and no build tasks are claimed.
- Existing running deployments may show unhealthy observations such as `assigned agent is offline`, but they should not be marked failed solely because the agent missed heartbeats.

## Triage

1. Check control-plane logs for heartbeat failures or scheduler errors:
   `journalctl -u forge-control-plane -n 200 --no-pager`
2. Check each worker service:
   `systemctl status forge-launcher forge-agent forge-exporter`
3. Verify the worker can reach the control plane:
   `curl -fsS http://CONTROL_PLANE_IP:8080/healthz`
4. Inspect cgroup and namespace errors if deployments are failing:
   `journalctl -u forge-launcher -u forge-agent -n 200 --no-pager`

## Recovery

1. Restart the agent:
   `systemctl restart forge-agent`
   This keeps apps running. Restarting `forge-launcher` stops every app on the worker; the control plane then marks them failed and retries them.
2. If the node is unavailable, provision a replacement worker with Terraform and rerun Ansible:
   `terraform apply`
   `ansible-playbook -i infra/ansible/inventory.ini infra/ansible/playbook.yml`
3. Pending deployments do not expire. They start as soon as a worker with enough free resources is online, so do not send the webhook again.

## Reading the agent log

- `heartbeat failed (status 0)`: the control plane cannot be reached. `status 401`: the token is not enrolled.
- `cannot report task N`: the task is done, and the agent repeats the report until it is accepted. It takes no other work in the meantime.

## Prevention

- Keep at least two workers online for production.
- `ForgeWorkerDiskFull` fires below 15 percent of free disk space. Watch the memory of the worker too.
- Give every worker its own token and an entry in `/etc/forge/agents.json` on the control plane. To revoke a worker, remove its entry and restart the control plane. Its apps start again on the other workers.
- Shut a revoked machine down. The control plane can no longer reach its agent, so the old copies of the apps keep running there with their secrets.
- An app stays on a worker that is only offline, because it may still be serving. A new version of the app goes to another worker, and the old one stops when the worker is back.
- Keep the agent token and control-plane URL in `/etc/forge/agent.env` managed by configuration management.
