# Runbook: Deployment Failure

## Symptoms

- A deployment enters `failed`.
- `ForgeDeploymentFailures`, `ForgeAppsDown` or `ForgeRoutesOutOfSync` alert fires.
- SSE logs show build, run, or health-check errors.

## Triage

Run the `curl` commands on the control plane, or use `https://BASE_DOMAIN` from elsewhere.

1. List recent deployments:
   `curl -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/deployments`
2. Watch live events:
   `curl -N -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/events`
3. Read the stored output of one deployment:
   `curl -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/deployments/DEPLOYMENT_ID/logs`
4. Check worker logs:
   `journalctl -u forge-agent -u forge-launcher -n 300 --no-pager`
   `app isolation is unavailable` means the launcher is not running; its log says why. `after exceeding its memory limit` means `resources.memory` is too low; it applies to the build as well. `timed out` refers to `FORGE_BUILD_TIMEOUT`. `health checks failed` while the app runs often means that it listens only on `127.0.0.1` instead of `0.0.0.0`.
   If every app on a worker became unreachable at once, run `sudo nft list table inet forge`. If the table is missing, something reloaded the firewall; the launcher puts it back within seconds, and its log says so. If that keeps happening, find out what changes the firewall.
5. Verify the app's `forge.yaml` has valid build commands, run command, port, health path, and resource limits.

A push that creates no deployment: open the delivery in the GitHub webhook settings and read the response. `401` means the secret is not the one of this repository, `409` that the app name belongs to another repository, and `ignored` that a newer commit exists or that the same delivery was already processed.

## Recovery

1. Fix the application repository or secret values.
2. Store missing secrets:
   `curl -X PUT -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" -H "Content-Type: application/json" -d '{"value":"..."}' http://127.0.0.1:8080/api/v1/apps/APP/secrets/KEY`
3. If it is the newest deployment of the app, requeue it:
   `curl -X POST -H "Authorization: Bearer $FORGE_ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/deployments/DEPLOYMENT_ID/retry`
4. To redeploy without a new commit, use the admin console's Redeploy HEAD action or call `POST /api/v1/deployments` with the repo and branch.
5. To return to a previous commit, use the admin console's Rollback action or call `POST /api/v1/deployments/DEPLOYMENT_ID/rollback`.
6. Push a new commit to trigger a fresh deployment when the fix lives in source control.

## Prevention

- Keep health checks cheap and deterministic.
- Prefer explicit runtime versions in `forge.yaml`.
- Set memory and CPU limits high enough for build spikes, not only steady-state runtime.
- A live app that exits is started again on its worker within seconds, up to five times; its log has the exit status. `ForgeAppsRestarting` fires when that happens often.
- A live app that does not answer fails after three failed probes in a row, and is built and started again. After three retries without 10 minutes of stable running in between it stays failed. If a newer deployment never went live, the last version that did is the one that is started again. `409` on a retry means that the old process has not been stopped yet; check that its worker is online.
- A deployment that stays `stopping` waits for its worker. If the worker is gone for good, remove it from the agent registry and restart the control plane.
- If `forge_routes_in_sync` is `0`, look for `route sync` in the control plane log. Apps keep running, and the routes are repaired as soon as Caddy answers.
