//! Tree operations run in a helper process: they can take long on trees that a build made large, and a failure there must not take the apps down.

use crate::sandbox::exit;
use crate::server::respond;
use nix::fcntl::OFlag;
use nix::sys::prctl::set_pdeathsig;
use nix::sys::signal::{SigSet, Signal};
use nix::sys::wait::waitpid;
use nix::unistd::{fork, pipe2, ForkResult, Pid};
use serde_json::Value;
use std::fs::File;
use std::io::{Read, Write};
use std::os::fd::{AsFd, BorrowedFd, OwnedFd};

/// Written by a helper that succeeded; anything else is an error message.
const DONE: &str = "done";

/// A running helper and the client waiting for it.
pub struct Job {
    pid: Pid,
    result: OwnedFd,
    client: OwnedFd,
    reply: Value,
}

impl Job {
    /// Starts `work` in a helper process. The client gets `reply` once it succeeds.
    pub fn start(client: OwnedFd, reply: Value, work: impl FnOnce() -> Result<(), String>) -> Result<Self, (OwnedFd, String)> {
        let (result, output) = match pipe2(OFlag::O_CLOEXEC) {
            Ok(pipe) => pipe,
            Err(e) => return Err((client, format!("cannot create job pipe: {e}"))),
        };
        // SAFETY: the launcher is single-threaded, so the child may run arbitrary code.
        match unsafe { fork() } {
            Ok(ForkResult::Child) => {
                let ready = set_pdeathsig(Signal::SIGKILL).and_then(|()| SigSet::empty().thread_set_mask());
                let outcome = ready.map_err(|e| format!("cannot set up job: {e}")).and_then(|()| work());
                let message = outcome.err().unwrap_or_else(|| DONE.into());
                let written = File::from(output).write_all(message.as_bytes());
                exit(i32::from(written.is_err()))
            }
            Ok(ForkResult::Parent { child }) => Ok(Self {
                pid: child,
                result,
                client,
                reply,
            }),
            Err(e) => Err((client, format!("cannot start job: {e}"))),
        }
    }

    /// Becomes readable when the helper finished.
    pub fn result(&self) -> BorrowedFd<'_> {
        self.result.as_fd()
    }

    /// Collects the helper, which has written its result or died, and answers the client.
    pub fn finish(self) {
        let mut message = String::new();
        let read = File::from(self.result).take(4096).read_to_string(&mut message);
        let _ = waitpid(self.pid, None);
        respond(
            &self.client,
            match read {
                Ok(_) if message == DONE => Ok(self.reply),
                Ok(_) if !message.is_empty() => Err(message),
                _ => Err("the tree operation ended unexpectedly".into()),
            },
        );
    }
}
