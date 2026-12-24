//! The launcher socket: who may connect, and the request and response framing.

use crate::apps::Apps;
use crate::protocol::{Request, MAX_REQUEST};
use nix::poll::{poll, PollFd, PollFlags, PollTimeout};
use nix::sys::socket::{accept4, bind, getsockopt, listen, recv, send, setsockopt, socket, sockopt, AddressFamily, Backlog, MsgFlags, SockFlag, SockType, UnixAddr};
use nix::sys::time::{TimeVal, TimeValLike};
use nix::unistd::{Gid, Uid};
use serde_json::{json, Value};
use std::fs;
use std::io::ErrorKind;
use std::os::fd::{AsFd, AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::fs::{lchown, PermissionsExt};
use std::path::Path;

/// Mapping shown for a process that lives in the initial user namespace.
const INITIAL_UID_MAP: [&str; 3] = ["0", "0", "4294967295"];
/// `SO_PEERPIDFD`, available since Linux 6.5 and not yet exported by the libc crate for every target.
const SO_PEERPIDFD: libc::c_int = 77;

/// Creates the socket, reachable only for root and the agent's group.
pub fn bind_socket(path: &Path, group: Gid) -> Result<OwnedFd, String> {
    match fs::remove_file(path) {
        Err(e) if e.kind() != ErrorKind::NotFound => return Err(format!("cannot replace {}: {e}", path.display())),
        _ => {}
    }
    let fail = |e: nix::errno::Errno| format!("cannot listen on {}: {e}", path.display());
    let listener = socket(AddressFamily::Unix, SockType::SeqPacket, SockFlag::SOCK_CLOEXEC | SockFlag::SOCK_NONBLOCK, None).map_err(fail)?;
    bind(listener.as_raw_fd(), &UnixAddr::new(path).map_err(fail)?).map_err(fail)?;
    lchown(path, None, Some(group.as_raw())).map_err(|e| format!("cannot restrict socket: {e}"))?;
    fs::set_permissions(path, fs::Permissions::from_mode(0o660)).map_err(|e| format!("cannot restrict socket: {e}"))?;
    listen(&listener, Backlog::new(8).map_err(fail)?).map_err(fail)?;
    Ok(listener)
}

fn peer_pidfd(client: &OwnedFd) -> std::io::Result<OwnedFd> {
    let mut fd: RawFd = -1;
    let mut size = std::mem::size_of::<RawFd>() as libc::socklen_t;
    // SAFETY: the kernel writes at most `size` bytes into `fd`, and both outlive the call.
    let result = unsafe { libc::getsockopt(client.as_raw_fd(), libc::SOL_SOCKET, SO_PEERPIDFD, (&mut fd as *mut RawFd).cast(), &mut size) };
    if result < 0 {
        return Err(std::io::Error::last_os_error());
    }
    // SAFETY: on success the kernel installed a new descriptor that nothing else owns.
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

/// Accepts only the agent. A matching UID is not enough: builds run under the same UID, but in a user namespace of their own.
fn authorize(client: &OwnedFd, agent: Uid) -> Result<(), String> {
    let peer = getsockopt(client, sockopt::PeerCredentials).map_err(|e| format!("cannot identify the client: {e}"))?;
    if peer.uid() != agent.as_raw() {
        return Err(format!("uid {} is not the agent", peer.uid()));
    }
    let pidfd = peer_pidfd(client).map_err(|e| format!("cannot identify the client process: {e}"))?;
    let map = fs::read_to_string(format!("/proc/{}/uid_map", peer.pid())).map_err(|e| format!("cannot inspect the client: {e}"))?;
    // Still alive after the read, so the PID was not reused and the map belongs to the client.
    let mut alive = [PollFd::new(pidfd.as_fd(), PollFlags::POLLIN)];
    if poll(&mut alive, PollTimeout::ZERO) != Ok(0) {
        return Err("client exited".into());
    }
    if !map.split_whitespace().eq(INITIAL_UID_MAP) {
        return Err("client runs in another user namespace".into());
    }
    Ok(())
}

fn receive(client: &OwnedFd) -> Result<Vec<u8>, String> {
    let mut buffer = vec![0u8; MAX_REQUEST];
    // MSG_TRUNC makes recv return the real size, so an oversized request is refused instead of cut.
    let size = recv(client.as_raw_fd(), &mut buffer, MsgFlags::MSG_TRUNC).map_err(|e| format!("cannot read request: {e}"))?;
    if size > MAX_REQUEST {
        return Err("request is too large".into());
    }
    buffer.truncate(size);
    Ok(buffer)
}

/// Serves one pending connection: one request, one response.
pub fn serve(listener: &OwnedFd, agent: Uid, apps: &mut Apps) {
    let Ok(client) = accept4(listener.as_raw_fd(), SockFlag::SOCK_CLOEXEC) else { return };
    // SAFETY: accept4 returned a new descriptor that nothing else owns.
    let client = unsafe { OwnedFd::from_raw_fd(client) };
    if let Err(error) = authorize(&client, agent) {
        log!("refused a connection: {error}");
        return;
    }
    let timeout = TimeVal::seconds(2);
    if setsockopt(&client, sockopt::ReceiveTimeout, &timeout).is_err() || setsockopt(&client, sockopt::SendTimeout, &timeout).is_err() {
        return;
    }
    match receive(&client).and_then(|raw| Request::parse(&raw)) {
        Ok(request) => apps.handle(request, client),
        Err(error) => respond(&client, Err(error)),
    }
}

/// Sends the only response of a connection.
pub fn respond(client: &OwnedFd, result: Result<Value, String>) {
    let mut response = result.unwrap_or_else(|error| {
        log!("request failed: {error}");
        json!({ "error": error })
    });
    response["ok"] = Value::Bool(response.get("error").is_none());
    if let Err(error) = send(client.as_raw_fd(), response.to_string().as_bytes(), MsgFlags::MSG_NOSIGNAL) {
        log!("cannot send response: {error}");
    }
}
