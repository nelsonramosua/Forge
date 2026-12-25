# ADR: a network of its own for every app and build

Status: accepted. Extends [forge-launcher.md](forge-launcher.md), which deferred this.

Evidence labels: **[M]** measured by `tests/container/network.py` or `two_workers.py` in Ubuntu 22.04 containers (WSL2 kernel 6.18); **[I]** inferred from code or documentation.

## Problem

Apps and builds share the network of the worker. An app can call the port of any other app on the worker without going through Caddy, reach services that listen only on the loopback address and connect to abstract Unix sockets **[M]**. It can also take a port that another app is about to use **[I]**.

## Decision

`forge-launcher` starts every app and every build command in its own network namespace. A pair of virtual interfaces connects it to the worker, which routes and translates addresses. Any failed step fails the task, as everywhere in the launcher.

```
app: eth0 198.18.x.y ── fappN :worker: nftables ── eth0 of the worker
```

### Addresses
- Apps get addresses from `198.18.0.0/16`, a range reserved for benchmarks that no cloud network uses. The launcher keeps them in memory; when it restarts, all apps are gone.
- `198.18.0.1` is the worker's side, on the dummy interface `forge-apps`. There is no bridge, so apps never share a link.
- Without a running app an address is unreachable, so a connection fails at once instead of leaving through the default route.

### Rules
One table, `inet forge`, which the launcher replaces when it starts. Only the map from port to app address changes afterwards.

| Traffic | Result |
|---|---|
| Other machine or the worker itself to `worker IP:PORT` | translated to the app that owns `PORT` |
| App to the internet and the private network | allowed, with the address of the worker |
| App to another app on the worker, directly or through `worker IP:PORT` | dropped |
| App to the worker itself | dropped, except DNS on `198.18.0.1` |
| App to `169.254.0.0/16` | dropped; the unit's `IPAddressDeny` stays as a second barrier |
| Other machine directly to the address of an app | dropped |
| Worker to the address of an app | allowed, for the health checks of the agent |

Two apps cannot get the same port: adding a used port to the map is an error, and the start fails.

### Names
A worker with `systemd-resolved` has `127.0.0.53` in `resolv.conf`, which is a different loopback inside the namespace. Then the app sees a `resolv.conf` with `198.18.0.1`, and Ansible makes `systemd-resolved` listen there too. A `resolv.conf` with other servers is left alone. Asking the cloud's server directly would not work on Oracle, where it has the address of the metadata service **[I]**.

### What else changes
- The agent probes the address that the launcher returns, not `127.0.0.1`. An app that listens only on `127.0.0.1` now fails its first health check. It was never reachable through Caddy.
- Only `PORT` over TCP reaches an app.
- Apps have no IPv6, and the address of a worker in `agents.json` must be IPv4.
- The worker needs `nft`, `ip` and `net.ipv4.ip_forward=1`. The launcher checks this when it starts and does not change the setting itself.

### Privileges
The launcher gets a seventh capability, `CAP_NET_ADMIN`, and runs `ip` and `nft` with arguments it builds from numbers only. The new process sets up its own interface before it drops all capabilities, so the launcher needs no permission to enter other namespaces.

## Alternatives
- **Landlock port rules:** need Linux 6.7, cover only TCP and only by port, and cannot tell another app's port from a database on the internet that uses the same number.
- **A bridge, as Docker does by default:** apps would share a link, so the separation would depend on bridge filtering.
- **A proxy process per app instead of translation:** needs no rules for incoming traffic but does not solve outgoing traffic, and it hides the address of the client.
- **netlink in Rust instead of the tools:** several hundred lines of privileged code for no gain in isolation.

## Remaining risks
- Apps on **different** workers are separated only by the cloud's firewall. On AWS it opens the app ports to the control plane alone, on Oracle to the whole private network, so there an app can call apps on other workers. The launcher cannot block them by number, because databases on the internet use ports in the same range.
- An app can still call the control plane and other machines in the private network. They require tokens.
- `nft flush ruleset`, for example by reloading `nftables.service`, removes the table. Apps are then unreachable and no longer separated from each other. The launcher compares the table every 5 seconds and restores it with the open ports in one step, also if only a part is missing **[M]**. A connection that an app opened to the worker in between survives that **[I]**.
- Other firewalls on the worker still apply. Oracle's Ubuntu images reject forwarded traffic by default **[I]**.
