//! Request format of the launcher socket. Every request is hostile input until `validate` has accepted it, and none carries a path.

use serde::Deserialize;
use std::collections::BTreeMap;

/// Largest accepted request, in bytes.
pub const MAX_REQUEST: usize = 128 * 1024;
/// First host UID used for apps; a deployment's UID is this base plus its ID.
pub const UID_BASE: u32 = 1_000_000_000;
const MAX_DEPLOYMENT: u32 = 999_999_999;
/// First host UID used for apps with a volume, right after the range of the deployments.
const VOLUME_UID_BASE: u32 = 2_000_000_000;
/// Keeps every UID below 2^31, which some tools need.
const MAX_VOLUME: u32 = 100_000_000;
const MAX_ENV: usize = 128;
/// Longest build timeout, in seconds.
const MAX_TIMEOUT: u32 = 24 * 60 * 60;

/// Identifies one deployment of one app.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Target {
    pub app: String,
    pub deployment: u32,
}

/// Persistent data of an app. All its deployments run under the UID of the volume, so that an old and a new version can use the files at the same time.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Volume {
    pub id: u32,
    /// Whether the volume may be created. Otherwise a missing one is an error.
    pub new: bool,
}

/// What a build command and an app have in common.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Work {
    pub target: Target,
    pub volume: Option<Volume>,
    pub commit: String,
    pub command: String,
    pub memory_bytes: u64,
    pub cpu: f64,
    pub task_id: i64,
    pub request_id: String,
}

/// Everything needed to run one build command.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BuildSpec {
    pub work: Work,
    pub timeout_seconds: u32,
}

/// Everything needed to start an app.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RunSpec {
    pub work: Work,
    pub env: BTreeMap<String, String>,
    pub port: u16,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub enum Request {
    /// Removes whatever is left of a deployment and creates an empty tree for the agent to clone into.
    Prepare { target: Target },
    /// Gives the checked out tree to the app's UID and records its commit. Git never runs on it again.
    Handoff { target: Target, volume: Option<Volume>, commit: String },
    /// Starts one build command in a tree that was handed over.
    Build(Box<BuildSpec>),
    /// Starts an app from a tree that was handed over.
    Run(Box<RunSpec>),
    /// Reports whether an app or build command is running, or how it ended.
    Status { target: Target },
    /// Returns the next chunk of buffered app output.
    Logs {},
    /// Starts an app again from now on whenever it ends by itself. Sent once it has passed its health checks.
    Keep { target: Target },
    /// Ends an app or build and removes its tree.
    Stop { target: Target },
}

impl Target {
    /// Returns the UID and GID the app runs under.
    pub fn uid(&self, volume: Option<&Volume>) -> u32 {
        volume.map_or(UID_BASE + self.deployment, Volume::uid)
    }

    fn validate(&self) -> Result<(), String> {
        let safe = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.');
        let bytes = self.app.as_bytes();
        if bytes.is_empty() || bytes.len() > 128 || !bytes[0].is_ascii_alphanumeric() || !bytes.iter().all(|b| safe(*b)) {
            return Err("invalid app name".into());
        }
        if self.deployment == 0 || self.deployment > MAX_DEPLOYMENT {
            return Err("deployment id out of range".into());
        }
        Ok(())
    }
}

impl Volume {
    pub fn uid(&self) -> u32 {
        VOLUME_UID_BASE + self.id
    }
}

fn validate_volume(volume: Option<&Volume>) -> Result<(), String> {
    if volume.is_some_and(|volume| volume.id == 0 || volume.id > MAX_VOLUME) {
        return Err("volume id out of range".into());
    }
    Ok(())
}

fn validate_commit(commit: &str) -> Result<(), String> {
    if matches!(commit.len(), 40 | 64) && commit.bytes().all(|b| b.is_ascii_hexdigit()) {
        Ok(())
    } else {
        Err("invalid commit sha".into())
    }
}

fn valid_env_key(key: &str) -> bool {
    let bytes = key.as_bytes();
    !bytes.is_empty() && bytes.len() <= 128 && !bytes[0].is_ascii_digit() && bytes.iter().all(|b| b.is_ascii_alphanumeric() || *b == b'_')
}

impl Work {
    fn validate(&self) -> Result<(), String> {
        self.target.validate()?;
        validate_volume(self.volume.as_ref())?;
        validate_commit(&self.commit)?;
        if self.command.is_empty() || self.command.contains('\0') {
            return Err("invalid command".into());
        }
        if self.memory_bytes < 1 << 20 {
            return Err("memory limit is missing or too small".into());
        }
        if !self.cpu.is_finite() || self.cpu < 0.01 || self.cpu > 1024.0 {
            return Err("cpu limit is missing or out of range".into());
        }
        if self.request_id.len() > 256 {
            return Err("request id is too long".into());
        }
        Ok(())
    }
}

impl BuildSpec {
    fn validate(&self) -> Result<(), String> {
        self.work.validate()?;
        if self.timeout_seconds == 0 || self.timeout_seconds > MAX_TIMEOUT {
            return Err("build timeout is missing or out of range".into());
        }
        Ok(())
    }
}

impl RunSpec {
    fn validate(&self) -> Result<(), String> {
        self.work.validate()?;
        if self.env.len() > MAX_ENV {
            return Err("too many environment variables".into());
        }
        if self.env.iter().any(|(key, value)| !valid_env_key(key) || value.contains('\0')) {
            return Err("invalid environment variable".into());
        }
        if self.port < 1024 {
            return Err("invalid port".into());
        }
        Ok(())
    }
}

impl Request {
    /// Parses and validates one request.
    pub fn parse(raw: &[u8]) -> Result<Self, String> {
        // serde errors can quote field values, which may be secrets, so only the position is reported.
        let request: Request = serde_json::from_slice(raw).map_err(|e| format!("malformed request at column {}", e.column()))?;
        match &request {
            Request::Prepare { target } | Request::Status { target } | Request::Keep { target } | Request::Stop { target } => target.validate()?,
            Request::Handoff { target, volume, commit } => {
                target.validate()?;
                validate_volume(volume.as_ref())?;
                validate_commit(commit)?;
            }
            Request::Build(spec) => spec.validate()?,
            Request::Run(spec) => spec.validate()?,
            Request::Logs {} => {}
        }
        Ok(request)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const SHA: &str = "0123456789abcdef0123456789abcdef01234567";

    fn run(extra: &str, app: &str, deployment: &str) -> String {
        format!(
            r#"{{"run":{{"work":{{"target":{{"app":"{app}","deployment":{deployment}}},"commit":"{SHA}","command":"true","memory_bytes":67108864,"cpu":0.5,"task_id":1,"request_id":"r"{extra}}},"env":{{"KEY":"v"}},"port":20000}}}}"#
        )
    }

    #[test]
    fn accepts_a_complete_run_request() {
        let Ok(Request::Run(spec)) = Request::parse(run("", "shop", "7").as_bytes()) else {
            panic!("rejected")
        };
        assert_eq!(spec.work.target.uid(spec.work.volume.as_ref()), UID_BASE + 7);
    }

    #[test]
    fn a_volume_decides_the_uid() {
        let with = |volume: &str| Request::parse(run(&format!(",\"volume\":{volume}"), "shop", "7").as_bytes());
        let Ok(Request::Run(spec)) = with(r#"{"id":5,"new":false}"#) else { panic!("rejected") };
        assert_eq!(spec.work.target.uid(spec.work.volume.as_ref()), VOLUME_UID_BASE + 5);
        for volume in [
            r#"{"id":0,"new":true}"#,
            r#"{"id":100000001,"new":true}"#,
            r#"{"id":5}"#,
            r#"{"id":5,"new":true,"path":"/etc"}"#,
            "5",
        ] {
            assert!(with(volume).is_err(), "{volume}");
        }
    }

    #[test]
    fn a_build_needs_a_timeout_and_takes_no_environment() {
        let build = run("", "shop", "7").replace("\"run\"", "\"build\"");
        let with = |tail: &str| build.replace("\"env\":{\"KEY\":\"v\"},\"port\":20000", tail);
        assert!(matches!(Request::parse(with("\"timeout_seconds\":60").as_bytes()), Ok(Request::Build(_))));
        assert!(Request::parse(with("\"timeout_seconds\":0").as_bytes()).is_err());
        assert!(Request::parse(with("\"timeout_seconds\":60,\"env\":{}").as_bytes()).is_err());
        assert!(Request::parse(build.as_bytes()).is_err());
    }

    #[test]
    fn rejects_unknown_fields_and_operations() {
        assert!(Request::parse(run(r#","path":"/etc""#, "shop", "7").as_bytes()).is_err());
        assert!(Request::parse(br#"{"stop":{"target":{"app":"a","deployment":1,"uid":0}}}"#).is_err());
        assert!(Request::parse(br#"{"exec":{}}"#).is_err());
    }

    #[test]
    fn rejects_unsafe_targets() {
        for app in ["", ".", "..", "../x", "a/b", "-a", "a b", "a\\u0000"] {
            assert!(Request::parse(run("", app, "7").as_bytes()).is_err(), "{app}");
        }
        for deployment in ["0", "-1", "1000000000", "4294967296", "1.5"] {
            assert!(Request::parse(run("", "shop", deployment).as_bytes()).is_err(), "{deployment}");
        }
    }

    #[test]
    fn rejects_missing_limits_and_bad_values() {
        let good = run("", "shop", "7");
        for (from, to) in [
            ("67108864", "0"),
            ("\"cpu\":0.5", "\"cpu\":0"),
            ("\"KEY\"", "\"BAD=KEY\""),
            ("\"KEY\"", "\"1KEY\""),
            ("20000", "80"),
            (SHA, "--help"),
        ] {
            assert!(Request::parse(good.replace(from, to).as_bytes()).is_err(), "{to}");
        }
    }

    #[test]
    fn errors_do_not_quote_request_contents() {
        let error = Request::parse(br#"{"stop":{"target":{"app":"a","deployment":"FAKE-secret"}}}"#).unwrap_err();
        assert!(!error.contains("FAKE-secret"), "{error}");
    }
}
