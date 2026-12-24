//! State of the running apps and the operations the agent may request.

use crate::cgroup::{AppCgroup, Cgroups};
use crate::jobs::Job;
use crate::logs::Ring;
use crate::protocol::{Request, RunSpec, Target};
use crate::sandbox::{base_env, spawn, Launch};
use crate::server::respond;
use crate::tree::Trees;
use nix::sys::wait::{waitpid, WaitPidFlag, WaitStatus};
use nix::unistd::{read, Gid, Pid, Uid};
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::os::fd::{AsFd, BorrowedFd, OwnedFd};
use std::path::PathBuf;

struct App {
    target: Target,
    task_id: i64,
    request_id: String,
    cgroup: AppCgroup,
    pid: Pid,
    pidfd: OwnedFd,
    output: Option<OwnedFd>,
    ring: Ring,
    /// Sequence number of the last log chunk served, used to rotate between apps.
    served: u64,
    exit_code: Option<i32>,
    oom_killed: bool,
}

/// All apps started by this launcher, keyed by deployment.
pub struct Apps {
    trees: Trees,
    cgroups: Cgroups,
    runtime_dir: PathBuf,
    agent: (Uid, Gid),
    apps: BTreeMap<u32, App>,
    /// Unfinished tree operations, at most one per deployment.
    jobs: BTreeMap<u32, Job>,
    sequence: u64,
}

/// A descriptor the main loop has to watch for an app.
pub enum Watch {
    Output(u32),
    Exit(u32),
    Job(u32),
}

impl App {
    /// Moves available output into the ring and closes the pipe at end of file.
    fn drain(&mut self) {
        let mut buffer = [0u8; 16 * 1024];
        // Bounded, so that one noisy app cannot keep the launcher from serving others.
        for _ in 0..16 {
            let Some(output) = &self.output else { return };
            match read(output, &mut buffer) {
                Ok(0) => self.output = None,
                Ok(count) => self.ring.push(&buffer[..count]),
                Err(nix::errno::Errno::EINTR) => {}
                Err(nix::errno::Errno::EAGAIN) => return,
                Err(_) => self.output = None,
            }
        }
    }

    /// Collects the exit status. Blocks only when `flags` lacks `WNOHANG`, which is safe once the cgroup was killed.
    fn reap(&mut self, flags: WaitPidFlag) {
        if self.exit_code.is_some() {
            return;
        }
        let code = match waitpid(self.pid, Some(flags)) {
            Ok(WaitStatus::Exited(_, code)) => code,
            Ok(WaitStatus::Signaled(_, signal, _)) => 128 + signal as i32,
            Ok(_) | Err(nix::errno::Errno::EINTR) => return,
            Err(_) => 127,
        };
        self.exit_code = Some(code);
        self.oom_killed = self.cgroup.oom_killed();
        let cause = if self.oom_killed { " after exceeding its memory limit" } else { "" };
        log!("{}/{} exited with status {code}{cause}", self.target.app, self.target.deployment);
    }
}

impl Apps {
    pub fn new(trees: Trees, cgroups: Cgroups, runtime_dir: PathBuf, agent: (Uid, Gid)) -> Self {
        Self {
            trees,
            cgroups,
            runtime_dir,
            agent,
            apps: BTreeMap::new(),
            jobs: BTreeMap::new(),
            sequence: 0,
        }
    }

    /// Executes a validated request and answers the client, at once or when its tree operation has finished.
    pub fn handle(&mut self, request: Request, client: OwnedFd) {
        let result = match request {
            Request::Status { target } => Ok(self.status(&target)),
            Request::Logs {} => Ok(self.logs()),
            Request::Run(spec) => self.idle(&spec.target).and_then(|()| self.run(*spec)),
            Request::Prepare { target } => match self.idle(&target).and_then(|()| self.stop(&target)) {
                Ok(()) => {
                    let (trees, agent, reply) = (self.trees.clone(), self.agent, json!({ "path": self.trees.path(&target) }));
                    return self.start(target.deployment, client, reply, move || trees.prepare(&target, agent.0, agent.1));
                }
                Err(error) => Err(error),
            },
            Request::Handoff { target, commit } => match self.idle(&target) {
                Ok(()) => {
                    let trees = self.trees.clone();
                    return self.start(target.deployment, client, json!({}), move || trees.handoff(&target, &commit));
                }
                Err(error) => Err(error),
            },
            Request::Stop { target } => match self.idle(&target).and_then(|()| self.stop(&target)) {
                Ok(()) => {
                    let trees = self.trees.clone();
                    return self.start(target.deployment, client, json!({}), move || trees.remove(&target));
                }
                Err(error) => Err(error),
            },
        };
        respond(&client, result);
    }

    fn idle(&self, target: &Target) -> Result<(), String> {
        if self.jobs.contains_key(&target.deployment) {
            return Err("another operation on this deployment is still running".into());
        }
        Ok(())
    }

    fn start(&mut self, deployment: u32, client: OwnedFd, reply: Value, work: impl FnOnce() -> Result<(), String>) {
        match Job::start(client, reply, work) {
            Ok(job) => {
                self.jobs.insert(deployment, job);
            }
            Err((client, error)) => respond(&client, Err(error)),
        }
    }

    fn run(&mut self, spec: RunSpec) -> Result<Value, String> {
        let target = spec.target;
        if self.apps.contains_key(&target.deployment) {
            return Err("this deployment was already started".into());
        }
        self.trees.verify(&target, &spec.commit)?;
        let tree = self.trees.path(&target);
        let home = tree.join("home");
        let mut env = base_env(home.to_str().ok_or("app root is not valid UTF-8")?);
        env.retain(|(key, _)| !spec.env.contains_key(key));
        env.extend(spec.env.into_iter().filter(|(key, _)| key != "PORT"));
        env.push(("PORT".into(), spec.port.to_string()));
        let launch = Launch {
            apps_root: self.trees.root().to_path_buf(),
            tree,
            runtime_dir: self.runtime_dir.clone(),
            uid: target.uid(),
            command: spec.command,
            env,
        };
        let cgroup = self.cgroups.create(target.deployment, spec.memory_bytes, spec.cpu)?;
        let started = cgroup.open().map_err(|e| format!("cannot open cgroup: {e}")).and_then(|dir| spawn(&launch, &dir));
        let child = match started {
            Ok(child) => child,
            Err(error) => {
                cgroup.kill()?;
                return Err(error);
            }
        };
        let pid = child.pid.as_raw();
        log!("started {}/{} as uid {} (pid {pid})", target.app, target.deployment, target.uid());
        let app = App {
            task_id: spec.task_id,
            request_id: spec.request_id,
            cgroup,
            pid: child.pid,
            pidfd: child.pidfd,
            output: Some(child.output),
            ring: Ring::default(),
            served: 0,
            exit_code: None,
            oom_killed: false,
            target,
        };
        self.apps.insert(app.target.deployment, app);
        Ok(json!({ "pid": pid }))
    }

    fn status(&mut self, target: &Target) -> Value {
        let Some(app) = self.apps.get_mut(&target.deployment).filter(|app| app.target == *target) else {
            return json!({ "state": "unknown" });
        };
        app.reap(WaitPidFlag::WNOHANG);
        match app.exit_code {
            None => json!({ "state": "running" }),
            Some(code) => json!({ "state": "exited", "exit_code": code, "oom_killed": app.oom_killed }),
        }
    }

    /// Returns one chunk of output, rotating between apps so that a noisy one does not starve the rest.
    fn logs(&mut self) -> Value {
        let running = self.apps.values().filter(|app| app.exit_code.is_none()).count();
        let Some(app) = self.apps.values_mut().filter(|app| !app.ring.is_empty()).min_by_key(|app| app.served) else {
            return json!({ "more": false, "running": running });
        };
        self.sequence += 1;
        app.served = self.sequence;
        let (data, dropped) = app.ring.take();
        json!({ "more": true, "running": running, "task_id": app.task_id, "request_id": app.request_id, "data": data, "dropped": dropped })
    }

    fn stop(&mut self, target: &Target) -> Result<(), String> {
        let Some(app) = self.apps.get_mut(&target.deployment) else { return Ok(()) };
        if app.target != *target {
            return Err("deployment belongs to another app".into());
        }
        // Read before the kill removes the cgroup; the status of a process that is killed here does not matter.
        app.reap(WaitPidFlag::WNOHANG);
        app.cgroup.kill()?;
        app.reap(WaitPidFlag::empty());
        self.apps.remove(&target.deployment);
        Ok(())
    }

    /// Lists every descriptor the main loop has to poll.
    pub fn watches(&self) -> Vec<(Watch, BorrowedFd<'_>)> {
        let mut watches = Vec::new();
        for (id, app) in &self.apps {
            if let Some(output) = &app.output {
                watches.push((Watch::Output(*id), output.as_fd()));
            }
            if app.exit_code.is_none() {
                watches.push((Watch::Exit(*id), app.pidfd.as_fd()));
            }
        }
        watches.extend(self.jobs.iter().map(|(id, job)| (Watch::Job(*id), job.result())));
        watches
    }

    /// Reacts to a watched descriptor becoming ready.
    pub fn ready(&mut self, watch: &Watch) {
        match watch {
            Watch::Output(id) => self.apps.get_mut(id).into_iter().for_each(App::drain),
            Watch::Exit(id) => self.apps.get_mut(id).into_iter().for_each(|app| app.reap(WaitPidFlag::WNOHANG)),
            Watch::Job(id) => self.jobs.remove(id).into_iter().for_each(Job::finish),
        }
    }

    /// Reports whether any app is still running.
    pub fn any_running(&self) -> bool {
        self.apps.values().any(|app| app.exit_code.is_none())
    }

    /// Kills whatever is left at shutdown.
    pub fn kill_all(&mut self) {
        for app in self.apps.values().filter(|app| app.exit_code.is_none()) {
            if let Err(error) = app.cgroup.kill() {
                log!("{}/{}: {error}", app.target.app, app.target.deployment);
            }
        }
    }
}
