//! `forge-launcher` starts Forge apps and builds on behalf of the unprivileged agent. It is single-threaded, opens no network connection and fails closed: if any isolation step is unavailable, nothing is started. See `docs/adr/forge-launcher.md`.

/// Logs one line. Unlike `eprintln!` it does not panic when stderr is gone, which would take every app down.
macro_rules! log {
    ($($message:tt)*) => {{
        use std::io::Write;
        let _ = writeln!(std::io::stderr(), "forge-launcher: {}", format_args!($($message)*));
    }};
}

mod apps;
mod cgroup;
mod jobs;
mod logs;
mod network;
mod protocol;
mod sandbox;
mod server;
mod tree;
mod volume;

use apps::{Apps, Watch};
use nix::poll::{poll, PollFd, PollFlags, PollTimeout};
use nix::sys::signal::{SigSet, Signal};
use nix::sys::signalfd::{SfdFlags, SignalFd};
use nix::unistd::{geteuid, User};
use std::os::fd::{AsFd, OwnedFd};
use std::os::unix::net::UnixDatagram;
use std::path::PathBuf;
use std::process::ExitCode;
use std::time::{Duration, Instant};

/// First kernel with `SO_PEERPIDFD`, which identifies the client without a PID-reuse race.
const MIN_KERNEL: (u32, u32) = (6, 5);
/// Time apps get to finish after SIGTERM. The unit's `TimeoutStopSec` has to be longer.
const SHUTDOWN_GRACE: Duration = Duration::from_secs(4);

fn env_path(key: &str, fallback: &str) -> PathBuf {
    std::env::var_os(key).filter(|value| !value.is_empty()).map_or_else(|| fallback.into(), PathBuf::from)
}

fn kernel_supported(release: &str) -> bool {
    let mut parts = release.split(|c: char| !c.is_ascii_digit()).map(|part| part.parse().unwrap_or(0));
    (parts.next().unwrap_or(0), parts.next().unwrap_or(0)) >= MIN_KERNEL
}

fn notify_ready() {
    // Abstract socket names are not needed: systemd passes a path for system services.
    if let Some(path) = std::env::var_os("NOTIFY_SOCKET") {
        if let Err(error) = UnixDatagram::unbound().and_then(|socket| socket.send_to(b"READY=1", path)) {
            log!("cannot notify systemd: {error}");
        }
    }
}

fn run() -> Result<(), String> {
    let release = std::fs::read_to_string("/proc/sys/kernel/osrelease").map_err(|e| format!("cannot read kernel version: {e}"))?;
    if !kernel_supported(&release) {
        return Err(format!("Linux {}.{} or newer is required, this is {}", MIN_KERNEL.0, MIN_KERNEL.1, release.trim()));
    }
    if !geteuid().is_root() {
        return Err("must run as root".into());
    }
    // The memory holds app secrets, which must not end up in a core dump.
    nix::sys::prctl::set_dumpable(false).map_err(|e| format!("cannot disable core dumps: {e}"))?;
    let user = std::env::var("FORGE_AGENT_USER").unwrap_or_else(|_| "forge".into());
    let agent = User::from_name(&user).ok().flatten().ok_or_else(|| format!("agent user {user} does not exist"))?;
    if agent.uid.is_root() {
        return Err("the agent must not run as root".into());
    }
    let socket = env_path("FORGE_LAUNCHER_SOCKET", "/run/forge-launcher/launcher.sock");
    let runtime_dir = socket
        .parent()
        .filter(|dir| dir.components().count() > 2)
        .ok_or("the socket needs its own directory")?
        .to_path_buf();
    let trees = tree::Trees::open(env_path("FORGE_AGENT_APP_ROOT", "/var/lib/forge-apps"))?;
    let volumes = volume::Volumes::open(env_path("FORGE_DATA_ROOT", "/var/lib/forge-data"))?;
    let cgroups = cgroup::Cgroups::init()?;
    let networks = network::Networks::init()?;

    let mut mask = SigSet::empty();
    mask.add(Signal::SIGTERM);
    mask.add(Signal::SIGINT);
    mask.thread_block().map_err(|e| format!("cannot block signals: {e}"))?;
    let signals = SignalFd::with_flags(&mask, SfdFlags::SFD_CLOEXEC | SfdFlags::SFD_NONBLOCK).map_err(|e| format!("cannot watch signals: {e}"))?;

    let listener = server::bind_socket(&socket, agent.gid)?;
    let mut apps = Apps::new(trees, volumes, cgroups, networks, runtime_dir, (agent.uid, agent.gid));
    notify_ready();
    log!("ready");

    loop {
        // Rounded up, so that a build has really expired when the wait ends.
        let timeout = apps
            .next_timeout()
            .map_or(PollTimeout::NONE, |left| PollTimeout::try_from(left.as_millis() + 1).unwrap_or(PollTimeout::MAX));
        if wait(&mut apps, Some((&listener, &signals)), timeout, agent.uid)? {
            break;
        }
        apps.expire();
    }

    // systemd sent SIGTERM to the whole cgroup, so the apps are already shutting down.
    let deadline = Instant::now() + SHUTDOWN_GRACE;
    while apps.any_running() && Instant::now() < deadline {
        wait(&mut apps, None, PollTimeout::from(50u8), agent.uid)?;
    }
    apps.kill_all();
    Ok(())
}

/// Waits for one round of events and handles them. Returns true when a termination signal arrived.
fn wait(apps: &mut Apps, control: Option<(&OwnedFd, &SignalFd)>, timeout: PollTimeout, agent: nix::unistd::Uid) -> Result<bool, String> {
    let (ready, connection, signal) = {
        let watches = apps.watches();
        let mut fds: Vec<PollFd> = watches.iter().map(|(_, fd)| PollFd::new(*fd, PollFlags::POLLIN)).collect();
        if let Some((listener, signals)) = control {
            fds.push(PollFd::new(listener.as_fd(), PollFlags::POLLIN));
            fds.push(PollFd::new(signals.as_fd(), PollFlags::POLLIN));
        }
        match poll(&mut fds, timeout) {
            Ok(_) | Err(nix::errno::Errno::EINTR) => {}
            Err(error) => return Err(format!("cannot wait for events: {error}")),
        }
        let fired: Vec<bool> = fds.iter().map(|fd| fd.revents().is_some_and(|events| !events.is_empty())).collect();
        let (app_events, control_events) = fired.split_at(watches.len());
        let ready: Vec<Watch> = watches.into_iter().zip(app_events).filter(|(_, fired)| **fired).map(|((watch, _), _)| watch).collect();
        (ready, control_events.first() == Some(&true), control_events.get(1) == Some(&true))
    };
    for watch in &ready {
        apps.ready(watch);
    }
    if signal {
        return Ok(true);
    }
    if let (true, Some((listener, _))) = (connection, control) {
        server::serve(listener, agent, apps);
    }
    Ok(false)
}

fn main() -> ExitCode {
    if std::env::args().nth(1).as_deref() == Some("--version") {
        println!("forge-launcher {}", env!("CARGO_PKG_VERSION"));
        return ExitCode::SUCCESS;
    }
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            log!("{error}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::kernel_supported;

    #[test]
    fn compares_kernel_versions() {
        for (release, supported) in [
            ("6.5.0-1", true),
            ("6.18.58.1-microsoft", true),
            ("7.0", true),
            ("6.4.9", false),
            ("5.15.0-1061-aws", false),
            ("", false),
        ] {
            assert_eq!(kernel_supported(release), supported, "{release}");
        }
    }
}
