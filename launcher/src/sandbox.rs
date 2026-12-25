//! Process creation: every app and build command starts as a new PID 1 with its own UID, namespaces and cgroup, no capabilities and a clean environment.

use nix::fcntl::{fcntl, FcntlArg, OFlag};
use nix::mount::{mount, MsFlags};
use nix::poll::{poll, PollFd, PollFlags, PollTimeout};
use nix::sys::signal::{kill, SaFlags, SigAction, SigHandler, SigSet, SigmaskHow, Signal};
use nix::sys::signalfd::{SfdFlags, SignalFd};
use nix::sys::wait::{waitpid, WaitPidFlag, WaitStatus};
use nix::unistd::{chdir, execv, execve, fork, pipe2, setgroups, setresgid, setresuid, setsid, ForkResult, Gid, Pid, Uid};
use std::ffi::{CString, OsString};
use std::fs::{self, DirBuilder, File};
use std::io::{Read, Write};
use std::net::Ipv4Addr;
use std::os::fd::{AsFd, AsRawFd, BorrowedFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::fs::DirBuilderExt;
use std::path::{Path, PathBuf};

use crate::network::{configure, resolver};

/// Written when every setup step has succeeded. A setup that ends without it has failed, whatever the reason.
const READY: &str = "ready";
/// Argument that makes the launcher act as PID 1 of an app.
pub const INIT: &str = "--init";
/// Descriptors of the new process: the status pipe and the pipe that asks PID 1 to stop the app.
const STATUS: RawFd = 3;
const STOP: RawFd = 4;

/// What to start and where.
pub struct Launch {
    /// Directory holding every deployment; hidden from the app except for its own entry.
    pub apps_root: PathBuf,
    /// Directory of this deployment.
    pub tree: PathBuf,
    /// Directory holding the data of every app. The app sees `data` there, or nothing.
    pub data_root: PathBuf,
    pub data: Option<PathBuf>,
    /// Directory of the launcher socket, hidden from the app.
    pub runtime_dir: PathBuf,
    /// Directory to use as /tmp. Without one, /tmp is empty and counts towards the memory limit.
    pub tmp: Option<PathBuf>,
    /// Address in the network of the app.
    pub address: Ipv4Addr,
    pub uid: u32,
    pub command: String,
    pub env: Vec<(String, String)>,
}

/// A started app, as seen by the launcher.
pub struct Child {
    pub pid: Pid,
    pub pidfd: OwnedFd,
    /// Read end of the app's stdout and stderr, non-blocking.
    pub output: OwnedFd,
    stop: OwnedFd,
}

impl Child {
    /// Asks PID 1 to send SIGTERM to every process of the app. The launcher cannot do that itself, because it lacks `CAP_KILL`.
    pub fn terminate(&self) {
        // Fails only if PID 1 is gone, and then nothing is left to stop.
        let _ = nix::unistd::write(&self.stop, &[1]);
    }
}

struct Prepared {
    argv: Vec<CString>,
    envp: Vec<CString>,
}

fn cstring(value: impl Into<Vec<u8>>) -> Result<CString, String> {
    CString::new(value).map_err(|_| "value contains a NUL byte".to_string())
}

/// Starts the app, lets `connect` set up its network and waits until its shell was executed or a setup step failed.
pub fn spawn(launch: &Launch, cgroup: &File, connect: impl FnOnce(Pid) -> Result<(), String>) -> Result<Child, String> {
    let prepared = Prepared {
        argv: vec![
            cstring("forge-launcher")?,
            cstring(INIT)?,
            cstring(launch.tree.join("src").into_os_string().into_encoded_bytes())?,
            cstring(launch.command.as_str())?,
        ],
        envp: launch.env.iter().map(|(k, v)| cstring(format!("{k}={v}"))).collect::<Result<_, _>>()?,
    };
    let (output_read, output_write) = pipe2(OFlag::O_CLOEXEC).map_err(|e| format!("cannot create output pipe: {e}"))?;
    let (error_read, error_write) = pipe2(OFlag::O_CLOEXEC).map_err(|e| format!("cannot create status pipe: {e}"))?;
    let (stop_read, stop_write) = pipe2(OFlag::O_CLOEXEC).map_err(|e| format!("cannot create stop pipe: {e}"))?;
    let (connected_read, connected_write) = pipe2(OFlag::O_CLOEXEC).map_err(|e| format!("cannot create network pipe: {e}"))?;

    let mut pidfd: RawFd = -1;
    // SAFETY: clone_args is a plain C struct for which all-zero is a valid value.
    let mut args: libc::clone_args = unsafe { std::mem::zeroed() };
    args.flags = (libc::CLONE_PIDFD | libc::CLONE_NEWPID | libc::CLONE_NEWNS | libc::CLONE_NEWIPC | libc::CLONE_NEWUTS | libc::CLONE_NEWNET) as u64 | libc::CLONE_INTO_CGROUP;
    args.pidfd = &mut pidfd as *mut RawFd as u64;
    args.exit_signal = libc::SIGCHLD as u64;
    args.cgroup = cgroup.as_raw_fd() as u64;
    // SAFETY: without CLONE_VM or a new stack this behaves like fork. The launcher is single-threaded, so the child may use any function, and `args` and `pidfd` outlive the call.
    let pid = unsafe { libc::syscall(libc::SYS_clone3, &mut args, std::mem::size_of::<libc::clone_args>()) };
    if pid == 0 {
        drop(connected_write);
        // Nothing runs before the network is ready. The pipe closes without a byte if that failed or the launcher is gone.
        if !matches!(File::from(connected_read).read(&mut [0u8; 1]), Ok(1)) {
            exit(127);
        }
        child(launch, &prepared, output_write.as_raw_fd(), error_write.as_raw_fd(), stop_read.as_raw_fd());
    }
    if pid < 0 {
        return Err(format!("cannot create namespaces for the app: {}", std::io::Error::last_os_error()));
    }
    // SAFETY: on success clone3 stored a new descriptor in `pidfd`, which nothing else owns.
    let pidfd = unsafe { OwnedFd::from_raw_fd(pidfd) };
    let pid = Pid::from_raw(pid as i32);
    drop(output_write);
    drop(error_write);
    drop(stop_read);
    drop(connected_read);
    if let Err(error) = connect(pid).and_then(|()| File::from(connected_write).write_all(&[1]).map_err(|e| format!("cannot continue: {e}"))) {
        let _ = nix::sys::signal::kill(pid, Signal::SIGKILL);
        let _ = waitpid(pid, None);
        return Err(format!("cannot connect the app: {error}"));
    }

    let mut message = String::new();
    let read = File::from(error_read).take(1024).read_to_string(&mut message);
    // Closing without more text means that the shell was executed; a failure after READY adds its reason.
    if read.is_err() || message != READY {
        let _ = nix::sys::signal::kill(pid, Signal::SIGKILL);
        let _ = waitpid(pid, None);
        return Err(format!(
            "cannot isolate the app: {}",
            match message.strip_prefix(READY).unwrap_or(&message) {
                "" => "setup ended unexpectedly",
                reason => reason,
            }
        ));
    }
    fcntl(&output_read, FcntlArg::F_SETFL(OFlag::O_NONBLOCK)).map_err(|e| format!("cannot configure output pipe: {e}"))?;
    Ok(Child {
        pid,
        pidfd,
        output: output_read,
        stop: stop_write,
    })
}

pub fn exit(code: i32) -> ! {
    // SAFETY: _exit takes no pointers and never returns; it skips the launcher's exit handlers on purpose.
    unsafe { libc::_exit(code) }
}

fn send(status: RawFd, message: &str) {
    // SAFETY: the pointer and length describe a live string, and write does not keep the pointer.
    unsafe { libc::write(status, message.as_ptr().cast(), message.len().min(1000)) };
}

fn report(status: RawFd, message: &str) -> ! {
    send(status, message);
    exit(127)
}

/// Runs in the new process as PID 1 of the app's namespace and never returns.
fn child(launch: &Launch, prepared: &Prepared, output: RawFd, error: RawFd, stop: RawFd) -> ! {
    // The pipes are moved to the lowest descriptors, so everything above them can be closed.
    if let Err(message) = redirect(output, error, stop) {
        report(error, &message);
    }
    if let Err(message) = configure(launch.address).and_then(|()| filesystem(launch)).and_then(|()| drop_privileges(launch.uid)) {
        report(STATUS, &message);
    }
    // This process is a copy of the launcher, whose memory holds the secrets of every app. It replaces itself before any code of the app runs.
    // SAFETY: only changes the flags of two descriptors that `redirect` opened, so that they survive the exec.
    unsafe {
        libc::fcntl(STATUS, libc::F_SETFD, 0);
        libc::fcntl(STOP, libc::F_SETFD, 0);
    }
    let failed = execve(c"/proc/self/exe", &prepared.argv, &prepared.envp);
    report(STATUS, &format!("cannot start PID 1: {}", failed.err().map_or_else(String::new, |e| e.to_string())))
}

/// Entry point of PID 1 after the exec, already isolated and with the UID of the app. Arguments: directory and command.
pub fn init_main(mut arguments: impl Iterator<Item = OsString>) -> ! {
    // SAFETY: only changes the flags of the two descriptors that `child` left open.
    unsafe {
        libc::fcntl(STATUS, libc::F_SETFD, libc::FD_CLOEXEC);
        libc::fcntl(STOP, libc::F_SETFD, libc::FD_CLOEXEC);
    }
    // Keeps the app, which has the same UID, away from this process.
    if let Err(message) = check(prctl(libc::PR_SET_DUMPABLE, 0), "cannot protect PID 1") {
        report(STATUS, &message);
    }
    let mut next = || arguments.next().and_then(|argument| CString::new(argument.into_encoded_bytes()).ok());
    let (Some(src), Some(command)) = (next(), next()) else {
        report(STATUS, "PID 1 needs a directory and a command")
    };
    let children = match watch_children() {
        Ok(children) => children,
        Err(e) => report(STATUS, &format!("cannot watch the app: {e}")),
    };
    send(STATUS, READY);
    // SAFETY: the process is single-threaded, so the forked child may keep running arbitrary code.
    match unsafe { fork() } {
        Ok(ForkResult::Child) => {
            let result = default_signals()
                .and_then(|()| setsid())
                .and_then(|_| chdir(src.as_c_str()))
                .and_then(|()| execv(c"/bin/sh", &[c"sh", c"-lc", command.as_c_str()]).map(|_| ()));
            report(STATUS, &format!("cannot execute the app: {}", result.err().map_or_else(String::new, |e| e.to_string())));
        }
        Ok(ForkResult::Parent { child }) => init(child, &children),
        Err(e) => report(STATUS, &format!("cannot fork: {e}")),
    }
}

/// Undoes what the Rust runtime and `watch_children` changed.
fn default_signals() -> nix::Result<()> {
    let default = SigAction::new(SigHandler::SigDfl, SaFlags::empty(), SigSet::empty());
    // SAFETY: installing the default disposition registers no handler function.
    unsafe { nix::sys::signal::sigaction(Signal::SIGPIPE, &default) }?;
    SigSet::empty().thread_set_mask()
}

/// Returns a descriptor that becomes readable when a child ends. The signal is blocked before the first child exists, so none is missed.
fn watch_children() -> nix::Result<SignalFd> {
    let mut signals = SigSet::empty();
    signals.add(Signal::SIGCHLD);
    signals.thread_swap_mask(SigmaskHow::SIG_SETMASK)?;
    SignalFd::with_flags(&signals, SfdFlags::SFD_CLOEXEC | SfdFlags::SFD_NONBLOCK)
}

/// PID 1: reaps orphans and exits with the app, which makes the kernel kill everything left in the namespace. Once asked to stop, it signals every process and waits for all of them, because a shell ends at SIGTERM before the server it started.
fn init(app: Pid, children: &SignalFd) -> ! {
    // SAFETY: closing a range of descriptors passes no pointers, and this process does not use these any more.
    unsafe { libc::close_range(0, STATUS as libc::c_uint, 0) };
    // SAFETY: `redirect` opened this descriptor, and nothing closes it before the process ends.
    let stop = unsafe { BorrowedFd::borrow_raw(STOP) };
    let (mut code, mut stopping) = (127, false);
    loop {
        match waitpid(None, Some(WaitPidFlag::WNOHANG)) {
            Ok(WaitStatus::StillAlive) => {}
            Err(nix::errno::Errno::ECHILD) => exit(code),
            Ok(ended) => {
                code = match ended {
                    WaitStatus::Exited(pid, status) if pid == app => status,
                    WaitStatus::Signaled(pid, signal, _) if pid == app => 128 + signal as i32,
                    _ => continue,
                };
                if stopping {
                    continue;
                }
                exit(code)
            }
            Err(_) => continue,
        }
        let mut events = [PollFd::new(children.as_fd(), PollFlags::POLLIN), PollFd::new(stop, PollFlags::POLLIN)];
        // Asked only once, so the second descriptor is left out afterwards.
        let watched = if stopping { 1 } else { 2 };
        let _ = poll(&mut events[..watched], PollTimeout::NONE);
        let asked = events[1].revents().is_some_and(|events| !events.is_empty());
        while matches!(children.read_signal(), Ok(Some(_))) {}
        if asked && !stopping {
            stopping = true;
            // All processes of the namespace but this one.
            let _ = kill(Pid::from_raw(-1), Signal::SIGTERM);
        }
    }
}

fn check(result: libc::c_int, what: &str) -> Result<(), String> {
    if result < 0 {
        Err(format!("{what}: {}", std::io::Error::last_os_error()))
    } else {
        Ok(())
    }
}

fn redirect(output: RawFd, error: RawFd, stop: RawFd) -> Result<(), String> {
    // SAFETY: these calls only take descriptors and a static C string. The process never returns to code that owns the replaced descriptors.
    unsafe {
        let null = libc::open(c"/dev/null".as_ptr(), libc::O_RDWR | libc::O_CLOEXEC);
        check(null, "cannot open /dev/null")?;
        // Moved out of the way first, so that no dup2 below overwrites a descriptor that is still needed.
        let output = libc::fcntl(output, libc::F_DUPFD_CLOEXEC, 10);
        let error = libc::fcntl(error, libc::F_DUPFD_CLOEXEC, 10);
        let stop = libc::fcntl(stop, libc::F_DUPFD_CLOEXEC, 10);
        check(output.min(error).min(stop), "cannot duplicate descriptors")?;
        check(libc::dup2(null, 0), "cannot redirect stdin")?;
        check(libc::dup2(output, 1), "cannot redirect stdout")?;
        check(libc::dup2(output, 2), "cannot redirect stderr")?;
        check(libc::dup3(error, STATUS, libc::O_CLOEXEC), "cannot keep the status pipe")?;
        check(libc::dup3(stop, STOP, libc::O_CLOEXEC), "cannot keep the stop pipe")?;
        check(libc::close_range(STOP as libc::c_uint + 1, libc::c_uint::MAX, 0), "cannot close inherited descriptors")
    }
}

fn mount_tmpfs(target: &str, options: &str) -> Result<(), String> {
    mount(Some("tmpfs"), target, Some("tmpfs"), MsFlags::MS_NOSUID | MsFlags::MS_NODEV, Some(options)).map_err(|e| format!("cannot mount tmpfs on {target}: {e}"))
}

/// Gives the app a private /proc, /tmp, /dev/shm and /dev/mqueue and hides every other deployment.
fn filesystem(launch: &Launch) -> Result<(), String> {
    const NONE: Option<&str> = None;
    mount(NONE, "/", NONE, MsFlags::MS_REC | MsFlags::MS_PRIVATE, NONE).map_err(|e| format!("cannot make mounts private: {e}"))?;

    let own = File::open(&launch.tree).map_err(|e| format!("cannot open the app tree: {e}"))?;
    let root = launch.apps_root.to_str().ok_or("app root is not valid UTF-8")?;
    mount_tmpfs(root, "mode=0755,size=64k")?;
    DirBuilder::new()
        .recursive(true)
        .mode(0o755)
        .create(&launch.tree)
        .map_err(|e| format!("cannot create mount point: {e}"))?;
    let source = format!("/proc/self/fd/{}", own.as_raw_fd());
    let flags = MsFlags::MS_NOSUID | MsFlags::MS_NODEV;
    mount(Some(source.as_str()), &launch.tree, NONE, MsFlags::MS_BIND, NONE).map_err(|e| format!("cannot mount the app tree: {e}"))?;
    mount(NONE, &launch.tree, NONE, MsFlags::MS_BIND | MsFlags::MS_REMOUNT | flags, NONE).map_err(|e| format!("cannot restrict the app tree: {e}"))?;
    mount(NONE, root, NONE, MsFlags::MS_REMOUNT | MsFlags::MS_RDONLY | flags, Some("mode=0755,size=64k")).map_err(|e| format!("cannot protect the app root: {e}"))?;

    let data_root = launch.data_root.to_str().ok_or("data root is not valid UTF-8")?;
    if let Some(data) = &launch.data {
        mount(Some(data), data_root, NONE, MsFlags::MS_BIND, NONE).map_err(|e| format!("cannot mount the data: {e}"))?;
        mount(NONE, data_root, NONE, MsFlags::MS_BIND | MsFlags::MS_REMOUNT | flags, NONE).map_err(|e| format!("cannot restrict the data: {e}"))?;
    } else {
        mount_tmpfs(data_root, "mode=0000,size=4k")?;
    }

    if let Some(tmp) = &launch.tmp {
        mount(Some(tmp), "/tmp", NONE, MsFlags::MS_BIND, NONE).map_err(|e| format!("cannot mount /tmp: {e}"))?;
        mount(NONE, "/tmp", NONE, MsFlags::MS_BIND | MsFlags::MS_REMOUNT | flags, NONE).map_err(|e| format!("cannot restrict /tmp: {e}"))?;
    } else {
        mount_tmpfs("/tmp", "mode=1777")?;
    }
    mount_tmpfs("/dev/shm", "mode=1777")?;
    // The inherited mount shows the host's queues, although the app has an IPC namespace of its own.
    if fs::exists("/dev/mqueue").unwrap_or(false) {
        mount(Some("mqueue"), "/dev/mqueue", Some("mqueue"), flags | MsFlags::MS_NOEXEC, NONE).map_err(|e| format!("cannot mount message queues: {e}"))?;
    }
    name_server()?;
    if fs::exists(&launch.runtime_dir).unwrap_or(false) {
        mount_tmpfs(launch.runtime_dir.to_str().ok_or("runtime directory is not valid UTF-8")?, "mode=0000,size=4k")?;
    }
    mount(Some("proc"), "/proc", Some("proc"), flags | MsFlags::MS_NOEXEC, NONE).map_err(|e| format!("cannot mount /proc: {e}"))
}

/// Replaces a resolv.conf that points to the loopback address of the worker, which the app cannot reach.
fn name_server() -> Result<(), String> {
    const FILE: &str = "/etc/resolv.conf";
    let Some(content) = fs::read_to_string(FILE).ok().as_deref().and_then(resolver) else {
        return Ok(());
    };
    let fail = |e: &dyn std::fmt::Display| format!("cannot replace {FILE}: {e}");
    let file = fs::canonicalize(FILE).map_err(|e| fail(&e))?;
    let directory = file.parent().unwrap_or(Path::new("/"));
    if directory == Path::new("/etc") {
        // Written to the private /dev/shm first, because a mount needs a source.
        let source = "/dev/shm/.resolv.conf";
        fs::write(source, content).map_err(|e| fail(&e))?;
        mount(Some(source), &file, None::<&str>, MsFlags::MS_BIND, None::<&str>).map_err(|e| fail(&e))?;
        return fs::remove_file(source).map_err(|e| fail(&e));
    }
    // systemd-resolved replaces its file, which would undo a mount on the file itself. This also hides its socket.
    mount_tmpfs(directory.to_str().ok_or("the path of resolv.conf is not valid UTF-8")?, "mode=0755,size=64k")?;
    fs::write(&file, content).map_err(|e| fail(&e))
}

fn prctl(option: libc::c_int, argument: libc::c_ulong) -> libc::c_int {
    // SAFETY: only options whose arguments are plain integers are used, and unused arguments are zero as the kernel requires.
    unsafe { libc::prctl(option, argument, 0 as libc::c_ulong, 0 as libc::c_ulong, 0 as libc::c_ulong) }
}

/// Switches to the app's UID for good.
fn drop_privileges(id: u32) -> Result<(), String> {
    for capability in 0..64 {
        if prctl(libc::PR_CAPBSET_DROP, capability) < 0 {
            if std::io::Error::last_os_error().raw_os_error() == Some(libc::EINVAL) && capability > 0 {
                break;
            }
            return Err(format!("cannot drop capabilities: {}", std::io::Error::last_os_error()));
        }
    }
    let (uid, gid) = (Uid::from_raw(id), Gid::from_raw(id));
    setgroups(&[]).map_err(|e| format!("cannot clear groups: {e}"))?;
    setresgid(gid, gid, gid).map_err(|e| format!("cannot switch group: {e}"))?;
    setresuid(uid, uid, uid).map_err(|e| format!("cannot switch user: {e}"))?;
    // Otherwise every app would share the session keyring of the launcher.
    // SAFETY: a null name asks for a new anonymous keyring, and no other pointer is passed.
    let keyring = unsafe { libc::syscall(libc::SYS_keyctl, libc::KEYCTL_JOIN_SESSION_KEYRING as libc::c_ulong, std::ptr::null::<libc::c_char>()) };
    // A kernel without keyrings has nothing to share.
    if keyring < 0 && std::io::Error::last_os_error().raw_os_error() != Some(libc::ENOSYS) {
        return Err(format!("cannot create a session keyring: {}", std::io::Error::last_os_error()));
    }
    check(prctl(libc::PR_SET_NO_NEW_PRIVS, 1), "cannot set no_new_privs")?;
    // Set after the UID change, which clears it. systemd also kills the whole unit cgroup when the launcher goes away.
    check(prctl(libc::PR_SET_PDEATHSIG, libc::SIGKILL as libc::c_ulong), "cannot set parent death signal")?;
    // The launcher blocks the signals that end it.
    SigSet::empty().thread_set_mask().map_err(|e| format!("cannot reset signal mask: {e}"))
}

/// Base environment of every app, before its own variables.
pub fn base_env(home: &str) -> Vec<(String, String)> {
    vec![
        ("PATH".into(), "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin".into()),
        ("LANG".into(), "C.UTF-8".into()),
        ("HOME".into(), home.into()),
    ]
}
