# Disposable worker for tests that need root, systemd and cgroup v2. Mirrors the Ubuntu 22.04 worker hosts.
FROM ubuntu:22.04
ENV container=docker
RUN apt-get update -qq \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
      ca-certificates curl dbus git iproute2 nftables openssl procps python3 python3-venv sqlite3 systemd systemd-sysv >/dev/null \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --create-home --home-dir /var/lib/forge-agent --shell /usr/sbin/nologin forge \
 && systemctl mask systemd-resolved systemd-networkd systemd-logind getty.target console-getty.service systemd-udevd systemd-udev-trigger
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
