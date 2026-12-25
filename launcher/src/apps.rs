//! State of the running apps and builds, and the operations the agent may request.

use crate::cgroup::{AppCgroup, Cgroups};
use crate::jobs::Job;
use crate::logs::{Ring, READ};
use crate::network::{AppNetwork, Networks};
use crate::protocol::{Request, RunSpec, Target, Work};
use crate::restarts::Restarts;
use crate::sandbox::{base_env, spawn, Child, Launch};
use crate::server::respond;
use crate::tree::Trees;
use crate::volume::Volumes;
use nix::sys::wait::{waitpid, WaitPidFlag, WaitStatus};
use nix::unistd::{read, Gid, Uid};
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::os::fd::{AsFd, BorrowedFd, OwnedFd};
use std::path::PathBuf;
use std::time::{Duration, Instant};

const APP_PIDS: u32 = 512;
/// Time between two checks of the network rules.
const NETWORK_CHECK: Duration = Duration::from_secs(5);
/// Compilers and package managers start far more processes and threads than an app.
const BUILD_PIDS: u32 = 2048;
/// Time an app gets to finish its work after SIGTERM. The unit's `TimeoutStopSec` has to be longer.
pub const STOP_GRACE: Duration = Duration::from_secs(10);

/// A running or finished app or build command.
struct App {
    target: Target,
    task_id: i64,
    request_id: String,
    cgroup: AppCgroup,
    network: AppNetwork,
    child: Child,
    /// Whether the output pipe is still open.
    has_output: bool,
    ring: Ring,
    /// Sequence number of the last log chunk served, used to rotate between apps.
    served: u64,
    exit_code: Option<i32>,
    oom_killed: bool,
    /// Set for build commands, which are killed at this time.
    deadline: Option<Instant>,
    timed_out: bool,
    started: Instant,
    /// What to start again if the app ends. Builds have none.
    spec: Option<Box<RunSpec>>,
    /// Set once the app has passed its health checks.
    restarts: Option<Restarts>,
    /// Set while an app that ended waits for its next start.
    restart_at: Option<Instant>,
    /// Set while the app may finish its work before it is stopped: the time it is killed, and who waits for that.
    stopping: Option<(Instant, OwnedFd)>,
}

/// All apps started by this launcher, keyed by deployment.
pub struct Apps {
    trees: Trees,
    volumes: Volumes,
    cgroups: Cgroups,
    networks: Networks,
    runtime_dir: PathBuf,
    agent: (Uid, Gid),
    apps: BTreeMap<u32, App>,
    /// Unfinished tree operations, at most one per deployment.
    jobs: BTreeMap<u32, Job>,
    sequence: u64,
    /// Number of times an app was started again, for the metrics.
    restarted: u64,
    network_checked: Instant,
}

/// A descriptor the main loop has to watch for an app.
pub enum Watch {
    Output(u32),
    Exit(u32),
    Job(u32),
}

impl App {
    /// Reports whether reading has to wait, because the output of a build must not be dropped.
    fn paused(&self) -> bool {
        self.deadline.is_some() && self.ring.is_full()
    }

    /// Moves available output into the ring and closes the pipe at end of file.
    fn drain(&mut self) {
        let mut buffer = [0u8; READ];
        // Bounded, so that one noisy app cannot keep the launcher from serving others.
        for _ in 0..16 {
            if self.paused() {
                return;
            }
            if !self.has_output {
                return;
            }
            match read(&self.child.output, &mut buffer) {
                Ok(0) => self.has_output = false,
                Ok(count) => self.ring.push(&buffer[..count]),
                Err(nix::errno::Errno::EINTR) => {}
                Err(nix::errno::Errno::EAGAIN) => return,
                Err(_) => self.has_output = false,
            }
        }
    }

    /// Collects the exit status. Blocks only when `flags` lacks `WNOHANG`, which is safe once the cgroup was killed.
    fn reap(&mut self, flags: WaitPidFlag) {
        if self.exit_code.is_some() {
            return;
        }
        let code = match waitpid(self.child.pid, Some(flags)) {
            Ok(WaitStatus::Exited(_, code)) => code,
            Ok(WaitStatus::Signaled(_, signal, _)) => 128 + signal as i32,
            Ok(_) | Err(nix::errno::Errno::EINTR) => return,
            Err(_) => 127,
        };
        self.exit_code = Some(code);
        self.network.disconnect();
        self.oom_killed = self.cgroup.oom_killed();
        let cause = if self.oom_killed { " after exceeding its memory limit" } else { "" };
        log!("{}/{} exited with status {code}{cause}", self.target.app, self.target.deployment);
        if self.stopping.is_none() {
            self.plan_restart(&format!("the app exited with status {code}{cause}"));
        }
    }

    /// From now on the app stays down, also if a stop fails and the app ends only later.
    fn forget_restarts(&mut self) {
        self.restarts = None;
        self.restart_at = None;
    }

    /// Decides when an app that ended starts again, and tells its log.
    fn plan_restart(&mut self, reason: &str) {
        let Some(restarts) = &mut self.restarts else { return };
        let delay = restarts.next(self.started.elapsed());
        self.restart_at = delay.map(|delay| Instant::now() + delay);
        let plan = delay.map_or("not started again, because this happened too often".into(), |delay| {
            format!("starting it again in {} s", delay.as_secs())
        });
        // Behind its own last words.
        self.drain();
        self.ring.push(format!("forge: {reason}; {plan}\n").as_bytes());
    }
}

impl Apps {
    pub fn new(trees: Trees, volumes: Volumes, cgroups: Cgroups, networks: Networks, runtime_dir: PathBuf, agent: (Uid, Gid)) -> Self {
        Self {
            trees,
            volumes,
            cgroups,
            networks,
            runtime_dir,
            agent,
            apps: BTreeMap::new(),
            jobs: BTreeMap::new(),
            sequence: 0,
            restarted: 0,
            network_checked: Instant::now(),
        }
    }

    /// Executes a validated request and answers the client, at once or when its tree operation has finished.
    pub fn handle(&mut self, request: Request, client: OwnedFd) {
        let result = match request {
            Request::Status { target } => Ok(self.status(&target)),
            Request::Logs {} => Ok(self.logs()),
            Request::Build(spec) => {
                let deadline = Instant::now() + Duration::from_secs(spec.timeout_seconds.into());
                self.run(spec.work, BTreeMap::new(), None, Some(deadline))
            }
            Request::Run(spec) => self.start_app(spec).map_err(|(_, error)| error),
            Request::Keep { target } => self.keep(&target),
            Request::Prepare { target } => match self.idle(&target).and_then(|()| self.stop(&target)) {
                Ok(()) => {
                    let (trees, agent, reply) = (self.trees.clone(), self.agent, json!({ "path": self.trees.path(&target) }));
                    return self.start(target.deployment, client, reply, move || trees.prepare(&target, agent.0, agent.1));
                }
                Err(error) => Err(error),
            },
            Request::Handoff { target, volume, commit } => match self.idle(&target) {
                Ok(()) => {
                    let trees = self.trees.clone();
                    return self.start(target.deployment, client, json!({}), move || trees.handoff(&target, target.uid(volume.as_ref()), &commit));
                }
                Err(error) => Err(error),
            },
            Request::Stop { target } => match self.idle(&target) {
                Ok(()) => return self.finish(target, client),
                Err(error) => Err(error),
            },
        };
        respond(&client, result);
    }

    fn idle(&self, target: &Target) -> Result<(), String> {
        let stopping = self.apps.get(&target.deployment).is_some_and(|app| app.stopping.is_some());
        if stopping || self.jobs.contains_key(&target.deployment) {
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

    /// Starts an app and remembers how. A failure gives the description back.
    fn start_app(&mut self, spec: Box<RunSpec>) -> Result<Value, (Box<RunSpec>, String)> {
        let mut env = spec.env.clone();
        env.insert("PORT".into(), spec.port.to_string());
        match self.run(spec.work.clone(), env, Some(spec.port), None) {
            Ok(reply) => {
                if let Some(app) = self.apps.get_mut(&spec.work.target.deployment) {
                    app.spec = Some(spec);
                }
                Ok(reply)
            }
            Err(error) => Err((spec, error)),
        }
    }

    fn keep(&mut self, target: &Target) -> Result<Value, String> {
        self.idle(target)?;
        let app = self.apps.get_mut(&target.deployment).filter(|app| app.target == *target && app.spec.is_some());
        let app = app.ok_or("this app was not started")?;
        app.reap(WaitPidFlag::WNOHANG);
        if app.exit_code.is_some() {
            return Err("the app has ended".into());
        }
        app.restarts.get_or_insert_default();
        Ok(json!({}))
    }

    /// Starts an app again that ended by itself, from the same tree and on the same port. It keeps the output that was not read yet.
    fn restart(&mut self, id: u32) {
        let Some(mut app) = self.apps.remove(&id) else { return };
        app.restart_at = None;
        // Only removes the empty cgroup, whose name the next start needs.
        let started = app.cgroup.kill().and_then(|()| {
            let mut spec = app.spec.take().ok_or("this app was not started")?;
            if let Some(volume) = &mut spec.work.volume {
                volume.new = false;
            }
            self.start_app(spec).map_err(|(spec, error)| {
                app.spec = Some(spec);
                error
            })
        });
        match started {
            Ok(_) => {
                self.restarted += 1;
                if let Some(next) = self.apps.get_mut(&id) {
                    app.drain();
                    (next.ring, next.served, next.restarts) = (app.ring, app.served, app.restarts);
                }
            }
            Err(error) => {
                log!("{}/{id}: {error}", app.target.app);
                // The time since the last start that worked is not a time without problems.
                app.started = Instant::now();
                app.plan_restart(&format!("the app could not be started: {error}"));
                self.apps.insert(id, app);
            }
        }
    }

    /// Starts an app, or a build command when there is a deadline.
    fn run(&mut self, work: Work, extra_env: BTreeMap<String, String>, port: Option<u16>, deadline: Option<Instant>) -> Result<Value, String> {
        let target = work.target;
        self.idle(&target)?;
        if let Some(previous) = self.apps.get(&target.deployment) {
            if previous.deadline.is_none() || previous.exit_code.is_none() {
                return Err("this deployment was already started".into());
            }
            // A finished build command makes room for the next one or for the app.
            self.stop(&target)?;
        }
        self.trees.verify(&target, &work.commit)?;
        let tree = self.trees.path(&target);
        let home = tree.join("home");
        let mut env = base_env(home.to_str().ok_or("app root is not valid UTF-8")?);
        env.retain(|(key, _)| !extra_env.contains_key(key));
        env.extend(extra_env);
        // A build gets the UID but not the data: a version that is never started must not change it.
        let data = match work.volume.as_ref().filter(|_| deadline.is_none()) {
            Some(volume) => {
                env.retain(|(key, _)| key != "DATA_DIR");
                env.push(("DATA_DIR".into(), self.volumes.root().to_str().ok_or("data root is not valid UTF-8")?.into()));
                Some(self.volumes.attach(&target, volume)?)
            }
            None => None,
        };
        let uid = target.uid(work.volume.as_ref());
        let mut network = self.networks.reserve(port)?;
        let address = network.address();
        let launch = Launch {
            address,
            apps_root: self.trees.root().to_path_buf(),
            tmp: deadline.map(|_| tree.join("tmp")),
            tree,
            data_root: self.volumes.root().to_path_buf(),
            data,
            runtime_dir: self.runtime_dir.clone(),
            uid,
            command: work.command,
            env,
        };
        let pids = if deadline.is_some() { BUILD_PIDS } else { APP_PIDS };
        let cgroup = self.cgroups.create(target.deployment, work.memory_bytes, work.cpu, pids)?;
        let started = cgroup
            .open()
            .map_err(|e| format!("cannot open cgroup: {e}"))
            .and_then(|dir| spawn(&launch, &dir, |pid| network.connect(pid)));
        let child = match started {
            Ok(child) => child,
            Err(error) => {
                network.disconnect();
                cgroup.kill()?;
                return Err(error);
            }
        };
        if work.volume.is_some() && deadline.is_none() {
            // Again after the start: one that begins just before a backup must not go unnoticed either.
            self.volumes.mark_start(&target).unwrap_or_else(|error| log!("{error}"));
        }
        let pid = child.pid.as_raw();
        let what = if deadline.is_some() { "building" } else { "started" };
        log!("{what} {}/{} as uid {} (pid {pid})", target.app, target.deployment, uid);
        let app = App {
            task_id: work.task_id,
            request_id: work.request_id,
            cgroup,
            network,
            child,
            has_output: true,
            ring: Ring::default(),
            served: 0,
            exit_code: None,
            oom_killed: false,
            deadline,
            timed_out: false,
            started: Instant::now(),
            spec: None,
            restarts: None,
            restart_at: None,
            stopping: None,
            target,
        };
        self.apps.insert(app.target.deployment, app);
        Ok(json!({ "pid": pid, "address": address.to_string() }))
    }

    fn status(&mut self, target: &Target) -> Value {
        let Some(app) = self.apps.get_mut(&target.deployment).filter(|app| app.target == *target) else {
            return json!({ "state": "unknown" });
        };
        app.reap(WaitPidFlag::WNOHANG);
        match app.exit_code {
            None => json!({ "state": "running" }),
            Some(code) => json!({
                "state": "exited",
                "exit_code": code,
                "oom_killed": app.oom_killed,
                "timed_out": app.timed_out,
                "output_pending": app.has_output || !app.ring.is_empty(),
            }),
        }
    }

    /// Returns one chunk of output, rotating between apps so that a noisy one does not starve the rest.
    fn logs(&mut self) -> Value {
        let running = self.apps.values().filter(|app| app.exit_code.is_none() && app.deadline.is_none()).count();
        let Some(app) = self.apps.values_mut().filter(|app| !app.ring.is_empty()).min_by_key(|app| app.served) else {
            return json!({ "more": false, "running": running, "restarts": self.restarted });
        };
        self.sequence += 1;
        app.served = self.sequence;
        let (data, dropped) = app.ring.take();
        json!({ "more": true, "running": running, "restarts": self.restarted, "task_id": app.task_id, "request_id": app.request_id, "data": data, "dropped": dropped })
    }

    /// Asks a running app to end and removes its tree afterwards. Builds have nothing to finish and are killed.
    fn finish(&mut self, target: Target, client: OwnedFd) {
        if let Some(app) = self.apps.get_mut(&target.deployment).filter(|app| app.target == target && app.deadline.is_none()) {
            app.forget_restarts();
            app.reap(WaitPidFlag::WNOHANG);
            if app.exit_code.is_none() {
                app.child.terminate();
                app.stopping = Some((Instant::now() + STOP_GRACE, client));
                return;
            }
        }
        self.remove(target, client);
    }

    fn remove(&mut self, target: Target, client: OwnedFd) {
        match self.stop(&target) {
            Ok(()) => {
                let trees = self.trees.clone();
                self.start(target.deployment, client, json!({}), move || trees.remove(&target));
            }
            Err(error) => respond(&client, Err(error)),
        }
    }

    /// Kills whatever is left of a deployment and forgets it.
    fn stop(&mut self, target: &Target) -> Result<(), String> {
        let Some(app) = self.apps.get_mut(&target.deployment) else { return Ok(()) };
        if app.target != *target {
            return Err("deployment belongs to another app".into());
        }
        app.forget_restarts();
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
            if app.has_output && !app.paused() {
                watches.push((Watch::Output(*id), app.child.output.as_fd()));
            }
            if app.exit_code.is_none() {
                watches.push((Watch::Exit(*id), app.child.pidfd.as_fd()));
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

    /// Checks from time to time that the network rules still exist.
    pub fn check_network(&mut self) {
        if self.network_checked.elapsed() < NETWORK_CHECK {
            return;
        }
        self.network_checked = Instant::now();
        match self.networks.restore(self.apps.values().map(|app| &app.network)) {
            Ok(false) => {}
            Ok(true) => log!("the network rules were incomplete and have been restored; something else on this worker changed them"),
            Err(error) => log!("cannot check the network rules: {error}"),
        }
    }

    /// Returns the time until the next app or build has to be killed or started again, or the network has to be checked.
    pub fn next_timeout(&self) -> Duration {
        let deadlines = self
            .apps
            .values()
            .filter(|app| app.exit_code.is_none())
            .filter_map(|app| app.deadline.or(app.stopping.as_ref().map(|(end, _)| *end)));
        let next = self.network_checked + NETWORK_CHECK;
        let starts = self.apps.values().filter_map(|app| app.restart_at);
        deadlines
            .chain(starts)
            .min()
            .map_or(next, |deadline| deadline.min(next))
            .saturating_duration_since(Instant::now())
    }

    /// Kills the builds that ran out of time, completes the stops of apps that have ended or used up theirs, and starts those again that crashed.
    pub fn expire(&mut self) {
        let now = Instant::now();
        let done = |app: &App| app.stopping.as_ref().is_some_and(|(end, _)| app.exit_code.is_some() || *end <= now);
        let stopped: Vec<u32> = self.apps.iter().filter(|(_, app)| done(app)).map(|(id, _)| *id).collect();
        for id in stopped {
            let Some(app) = self.apps.get_mut(&id) else { continue };
            let Some((_, client)) = app.stopping.take() else { continue };
            if app.exit_code.is_none() {
                log!("{}/{} did not end within {} s and is killed", app.target.app, id, STOP_GRACE.as_secs());
            }
            let target = app.target.clone();
            self.remove(target, client);
        }
        let crashed: Vec<u32> = self
            .apps
            .iter()
            .filter(|(_, app)| app.restart_at.is_some_and(|start| start <= now))
            .map(|(id, _)| *id)
            .collect();
        for id in crashed {
            self.restart(id);
        }
        for app in self
            .apps
            .values_mut()
            .filter(|app| app.exit_code.is_none() && app.deadline.is_some_and(|deadline| deadline <= now))
        {
            log!("{}/{} ran out of time", app.target.app, app.target.deployment);
            app.timed_out = true;
            match app.cgroup.kill() {
                Ok(()) => app.reap(WaitPidFlag::empty()),
                Err(error) => {
                    log!("{}/{}: {error}", app.target.app, app.target.deployment);
                    // Tried again later instead of at once, so that a stuck process does not keep the launcher busy.
                    app.deadline = Some(now + Duration::from_secs(30));
                }
            }
        }
    }

    /// Reports whether any app is still running.
    pub fn any_running(&self) -> bool {
        self.apps.values().any(|app| app.exit_code.is_none())
    }

    /// Asks every app to end at shutdown. Builds are killed at once.
    pub fn terminate_all(&mut self) {
        for app in self.apps.values().filter(|app| app.exit_code.is_none() && app.stopping.is_none()) {
            if app.deadline.is_none() {
                app.child.terminate();
            } else if let Err(error) = app.cgroup.kill() {
                log!("{}/{}: {error}", app.target.app, app.target.deployment);
            }
        }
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
