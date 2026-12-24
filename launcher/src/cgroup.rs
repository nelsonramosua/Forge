//! Cgroup v2 handling inside the subtree that systemd delegates to the launcher unit.

use std::fs::{self, File};
use std::io;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

const CPU_PERIOD_US: u64 = 100_000;

/// The delegated subtree that holds one cgroup per app.
pub struct Cgroups {
    base: PathBuf,
}

/// Cgroup of one app.
pub struct AppCgroup {
    path: PathBuf,
}

fn write(path: &Path, value: &str) -> Result<(), String> {
    fs::write(path, value).map_err(|e| format!("cannot write {}: {e}", path.display()))
}

impl Cgroups {
    /// Moves the launcher into its own leaf, enables the controllers for apps and clears cgroups left by an earlier instance.
    pub fn init() -> Result<Self, String> {
        let own = fs::read_to_string("/proc/self/cgroup").map_err(|e| format!("cannot read own cgroup: {e}"))?;
        let relative = own
            .trim()
            .strip_prefix("0::")
            .filter(|p| p.len() > 1)
            .ok_or("a delegated cgroup v2 subtree is required (systemd Delegate=yes)")?;
        let base = Path::new("/sys/fs/cgroup").join(relative.trim_start_matches('/'));
        let leaf = base.join("launcher");
        fs::create_dir_all(&leaf).map_err(|e| format!("cgroup v2 is not writable, isolation is unavailable: {e}"))?;
        write(&leaf.join("cgroup.procs"), &std::process::id().to_string())?;
        write(&base.join("cgroup.subtree_control"), "+cpu +memory +pids")?;
        for entry in fs::read_dir(&base).map_err(|e| e.to_string())?.flatten() {
            if entry.file_name().to_string_lossy().starts_with("app-") {
                AppCgroup { path: entry.path() }.kill()?;
            }
        }
        Ok(Self { base })
    }

    /// Creates the cgroup of one app with every limit applied.
    pub fn create(&self, deployment: u32, memory_bytes: u64, cpu: f64, pids: u32) -> Result<AppCgroup, String> {
        let path = self.base.join(format!("app-{deployment}"));
        fs::create_dir(&path).map_err(|e| format!("cannot create cgroup: {e}"))?;
        let cgroup = AppCgroup { path };
        let quota = (cpu * CPU_PERIOD_US as f64) as u64;
        let limits = [
            ("memory.max", memory_bytes.to_string()),
            ("memory.oom.group", "1".into()),
            ("cpu.max", format!("{} {CPU_PERIOD_US}", quota.max(1000))),
            ("pids.max", pids.to_string()),
        ];
        let mut result = limits.iter().try_for_each(|(file, value)| write(&cgroup.path.join(file), value));
        // The file only exists on kernels with swap accounting; without swap there is nothing to limit.
        let swap = cgroup.path.join("memory.swap.max");
        if result.is_ok() && swap.exists() {
            result = write(&swap, "0");
        }
        if let Err(error) = result {
            let _ = fs::remove_dir(&cgroup.path);
            return Err(error);
        }
        Ok(cgroup)
    }
}

impl AppCgroup {
    /// Opens the cgroup directory, so that a process can be created directly inside it.
    pub fn open(&self) -> io::Result<File> {
        File::open(&self.path)
    }

    /// Reports whether the kernel killed the app for exceeding its memory limit.
    pub fn oom_killed(&self) -> bool {
        let events = fs::read_to_string(self.path.join("memory.events")).unwrap_or_default();
        events.lines().any(|line| line.strip_prefix("oom_kill ").is_some_and(|count| count != "0"))
    }

    /// Kills every process, waits until none is left and removes the cgroup. Repeating it is harmless.
    pub fn kill(&self) -> Result<(), String> {
        if !self.path.exists() {
            return Ok(());
        }
        write(&self.path.join("cgroup.kill"), "1")?;
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            let events = fs::read_to_string(self.path.join("cgroup.events")).map_err(|e| format!("cannot read cgroup state: {e}"))?;
            if events.lines().any(|line| line == "populated 0") && fs::remove_dir(&self.path).is_ok() {
                return Ok(());
            }
            if Instant::now() > deadline {
                return Err("processes are still running after cgroup.kill".into());
            }
            std::thread::sleep(Duration::from_millis(2));
        }
    }
}
