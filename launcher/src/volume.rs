//! Persistent data of apps. A volume outlives the deployments that use it, and nothing here ever deletes one.

use crate::protocol::{Target, Volume};
use crate::tree::check_root;
use std::fs::{self, DirBuilder, File, FileTimes};
use std::io::ErrorKind;
use std::os::unix::fs::{DirBuilderExt, MetadataExt};
use std::path::{Path, PathBuf};
use std::time::SystemTime;

/// Root of all volumes. An app sees its own volume at this path.
pub struct Volumes {
    root: PathBuf,
}

impl Volumes {
    pub fn open(root: PathBuf) -> Result<Self, String> {
        check_root(&root)?;
        Ok(Self { root })
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    /// Returns the directory of a volume, which nobody but root can replace. Only a new one may be missing: starting an app without the data it already had would look like a loss of everything, and hide that a disk is not mounted.
    pub fn attach(&self, target: &Target, volume: &Volume) -> Result<PathBuf, String> {
        let parent = self.root.join(&target.app);
        let path = parent.join(volume.id.to_string());
        let fail = |e: std::io::Error| format!("cannot open the data in {}: {e}", path.display());
        if volume.new {
            create(&parent, None).map_err(fail)?;
            create(&path, Some(volume.uid())).map_err(fail)?;
        }
        let meta = fs::symlink_metadata(&path).map_err(|e| match e.kind() {
            ErrorKind::NotFound => format!("the data of this app is missing: {} does not exist", path.display()),
            _ => fail(e),
        })?;
        if !meta.is_dir() {
            return Err(format!("{} is not a directory", path.display()));
        }
        let owner = meta.uid();
        if owner != volume.uid() {
            return Err(format!("the data in {} belongs to UID {owner} instead of {}", path.display(), volume.uid()));
        }
        self.mark_start(target)?;
        Ok(path)
    }

    /// Changes the time of the directory that holds the volume, which the app cannot reach. The backup job compares it, so that it never keeps a copy during which a version started, however short it ran.
    pub fn mark_start(&self, target: &Target) -> Result<(), String> {
        let parent = self.root.join(&target.app);
        File::open(&parent)
            .and_then(|directory| directory.set_times(FileTimes::new().set_modified(SystemTime::now())))
            .map_err(|e| format!("cannot mark {}: {e}", parent.display()))
    }
}

/// Creates a private directory unless it exists. It gets its owner before its name, so an interrupted start leaves no volume that belongs to root.
fn create(path: &Path, owner: Option<u32>) -> std::io::Result<()> {
    if fs::symlink_metadata(path).is_ok() {
        return Ok(());
    }
    let Some(owner) = owner else {
        return DirBuilder::new().mode(0o700).create(path);
    };
    let unfinished = path.with_extension("new");
    match fs::remove_dir(&unfinished) {
        Err(e) if e.kind() != ErrorKind::NotFound => return Err(e),
        _ => {}
    }
    DirBuilder::new().mode(0o700).create(&unfinished)?;
    std::os::unix::fs::lchown(&unfinished, Some(owner), Some(owner))?;
    fs::rename(&unfinished, path)
}
