//! Deployment trees: creation, the ownership change after a build, the recorded commit and removal.

use crate::protocol::Target;
use nix::dir::Dir;
use nix::errno::Errno;
use nix::fcntl::{renameat, AtFlags, OFlag, AT_FDCWD};
use nix::sys::stat::{fchmod, fstat, fstatat, FileStat, Mode, SFlag};
use nix::unistd::{fchown, fchownat, unlinkat, Gid, Uid, UnlinkatFlags};
use std::collections::HashMap;
use std::ffi::OsStr;
use std::fs::{self, DirBuilder, OpenOptions};
use std::io::{ErrorKind, Read, Write};
use std::os::fd::AsFd;
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

/// Directories inside a deployment that the build may write to. `tmp` is the `/tmp` of builds.
const WRITABLE: [&str; 3] = ["src", "home", "tmp"];
/// Deepest directory nesting accepted from a repository, which also bounds recursion and open descriptors.
const MAX_DEPTH: usize = 200;

/// Most entries accepted from a repository.
const MAX_ENTRIES: usize = 2_000_000;
/// Longest time spent on removing one tree. Only a process that keeps adding files can use it up.
const REMOVE_TIMEOUT: Duration = Duration::from_secs(300);

/// Root of all deployment trees.
#[derive(Clone)]
pub struct Trees {
    root: PathBuf,
}

type Links = HashMap<(u64, u64), (libc::nlink_t, libc::nlink_t)>;

/// Refuses a directory when anyone but root could swap it or one of its parents.
pub fn check_root(root: &Path) -> Result<(), String> {
    for dir in root.ancestors() {
        let meta = fs::symlink_metadata(dir).map_err(|e| format!("{}: {e}", dir.display()))?;
        if !meta.is_dir() || meta.uid() != 0 || meta.mode() & 0o022 != 0 {
            return Err(format!("{} must be a directory that only root can write to", dir.display()));
        }
    }
    Ok(())
}

impl Trees {
    pub fn open(root: PathBuf) -> Result<Self, String> {
        check_root(&root)?;
        Ok(Self { root })
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    /// Returns the directory of a deployment.
    pub fn path(&self, target: &Target) -> PathBuf {
        self.root.join(&target.app).join(target.deployment.to_string())
    }

    /// Replaces a deployment's directory with an empty one whose writable parts belong to `owner`.
    pub fn prepare(&self, target: &Target, owner: Uid, group: Gid) -> Result<(), String> {
        self.remove(target)?;
        let path = self.path(target);
        let create = || -> std::io::Result<()> {
            let mut builder = DirBuilder::new();
            builder.mode(0o755);
            match builder.create(self.root.join(&target.app)) {
                Err(e) if e.kind() != ErrorKind::AlreadyExists => return Err(e),
                _ => {}
            }
            builder.create(&path)?;
            for name in WRITABLE {
                let dir = path.join(name);
                DirBuilder::new().mode(0o700).create(&dir)?;
                std::os::unix::fs::lchown(&dir, Some(owner.as_raw()), Some(group.as_raw()))?;
            }
            Ok(())
        };
        create().map_err(|e| format!("cannot create {}: {e}", path.display()))
    }

    /// Gives a checked out tree to `owner`, the UID of the app, and then records the commit, so a recorded commit implies a finished handoff.
    pub fn handoff(&self, target: &Target, owner: u32, commit: &str) -> Result<(), String> {
        let path = self.path(target);
        let revision = path.join("revision");
        if fs::symlink_metadata(&revision).is_ok() {
            return Err("tree was already handed over".into());
        }
        let dirs = WRITABLE.map(|name| path.join(name));
        // Nothing is changed before everything has been checked: a chown through an outside hard link cannot be undone safely.
        check_trees(&dirs)?;
        for dir in &dirs {
            chown_tree(dir, owner)?;
        }
        let mut file = OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW)
            .open(&revision)
            .map_err(|e| format!("cannot record commit: {e}"))?;
        file.write_all(commit.as_bytes()).map_err(|e| format!("cannot record commit: {e}"))
    }

    /// Checks that the tree was handed over for exactly this commit.
    pub fn verify(&self, target: &Target, commit: &str) -> Result<(), String> {
        let mut recorded = String::new();
        OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW)
            .open(self.path(target).join("revision"))
            .and_then(|file| file.take(128).read_to_string(&mut recorded))
            .map_err(|_| "no recorded commit for this deployment; it was not checked out here".to_string())?;
        if recorded != commit {
            return Err("recorded commit does not match the requested commit".into());
        }
        Ok(())
    }

    /// Deletes a deployment's tree. A missing tree is not an error.
    pub fn remove(&self, target: &Target) -> Result<(), String> {
        let path = self.path(target);
        match remove_tree(&path) {
            Ok(()) | Err(Errno::ENOENT) => {
                // Fails while other deployments of the app exist, which is fine.
                let _ = fs::remove_dir(self.root.join(&target.app));
                Ok(())
            }
            Err(e) => Err(format!("cannot remove {}: {e}", path.display())),
        }
    }
}

const DIR_FLAGS: OFlag = OFlag::O_RDONLY.union(OFlag::O_DIRECTORY).union(OFlag::O_NOFOLLOW).union(OFlag::O_CLOEXEC);

/// Lists a directory without `.` and `..`.
fn list(dir: &mut Dir) -> nix::Result<Vec<Vec<u8>>> {
    let names = dir.iter().map(|entry| entry.map(|entry| entry.file_name().to_bytes().to_vec()));
    names.filter(|name| !matches!(name.as_deref(), Ok(b"." | b".."))).collect()
}

/// Deletes a directory whose contents are hostile. Instead of descending it moves every subdirectory up to the top, so neither depth nor path length matters and only two directories are open at a time.
fn remove_tree(path: &Path) -> nix::Result<()> {
    let deadline = Instant::now() + REMOVE_TIMEOUT;
    let mut counter = 0u64;
    loop {
        let mut top = Dir::open(path, DIR_FLAGS, Mode::empty())?;
        let names = list(&mut top)?;
        if names.is_empty() {
            return unlinkat(AT_FDCWD, path, UnlinkatFlags::RemoveDir);
        }
        if Instant::now() > deadline {
            return Err(Errno::ETIMEDOUT);
        }
        for name in &names {
            remove_entry(&top, OsStr::from_bytes(name), &mut counter)?;
        }
    }
}

/// Deletes one entry of `top`, moving the subdirectories of a directory into `top` for a later round.
fn remove_entry(top: &Dir, name: &OsStr, counter: &mut u64) -> nix::Result<()> {
    let mut dir = match Dir::openat(top.as_fd(), name, DIR_FLAGS, Mode::empty()) {
        Ok(dir) => dir,
        Err(Errno::ENOTDIR | Errno::ELOOP) => return ignore_missing(unlinkat(top.as_fd(), name, UnlinkatFlags::NoRemoveDir)),
        Err(error) => return ignore_missing(Err(error)),
    };
    // In a sticky directory only the owner may delete, and the launcher deliberately lacks CAP_FOWNER.
    fchown(dir.as_fd(), Some(Uid::from_raw(0)), Some(Gid::from_raw(0)))?;
    for child in list(&mut dir)? {
        let child = OsStr::from_bytes(&child);
        let stat = match fstatat(dir.as_fd(), child, AtFlags::AT_SYMLINK_NOFOLLOW) {
            Err(Errno::ENOENT) => continue,
            stat => stat?,
        };
        if stat.st_mode & libc::S_IFMT != libc::S_IFDIR {
            ignore_missing(unlinkat(dir.as_fd(), child, UnlinkatFlags::NoRemoveDir))?;
            continue;
        }
        loop {
            *counter += 1;
            match renameat(dir.as_fd(), child, top.as_fd(), format!("removing-{counter}").as_str()) {
                // The name is taken by an earlier, interrupted removal.
                Err(Errno::ENOTEMPTY | Errno::EEXIST | Errno::ENOTDIR) => {}
                result => break ignore_missing(result)?,
            }
        }
    }
    match unlinkat(top.as_fd(), name, UnlinkatFlags::RemoveDir) {
        // Something was added meanwhile; the next round takes care of it.
        Err(Errno::ENOTEMPTY) => Ok(()),
        result => ignore_missing(result),
    }
}

fn ignore_missing(result: nix::Result<()>) -> nix::Result<()> {
    match result {
        Err(Errno::ENOENT) => Ok(()),
        result => result,
    }
}

/// Visits every entry below `dir` by descriptor, without following symlinks or crossing mounts.
fn walk(dir: &mut Dir, device: u64, depth: usize, visit: &mut dyn FnMut(&Dir, &OsStr, &FileStat) -> Result<(), String>) -> Result<(), String> {
    if depth > MAX_DEPTH {
        return Err("directories are nested too deeply".into());
    }
    let names = list(dir).map_err(|e| format!("cannot read directory: {e}"))?;
    for name in names {
        let name = OsStr::from_bytes(&name);
        let stat = fstatat(dir.as_fd(), name, AtFlags::AT_SYMLINK_NOFOLLOW).map_err(|e| format!("cannot inspect {name:?}: {e}"))?;
        if stat.st_dev != device {
            return Err(format!("{name:?} is on another filesystem"));
        }
        visit(dir, name, &stat)?;
        if SFlag::from_bits_truncate(stat.st_mode & SFlag::S_IFMT.bits()) == SFlag::S_IFDIR {
            let mut child = Dir::openat(dir.as_fd(), name, DIR_FLAGS, Mode::empty()).map_err(|e| format!("cannot open {name:?}: {e}"))?;
            walk(&mut child, device, depth + 1, visit)?;
        }
    }
    Ok(())
}

fn open_dir(path: &Path) -> Result<(Dir, u64), String> {
    let dir = Dir::open(path, DIR_FLAGS, Mode::empty()).map_err(|e| format!("cannot open {}: {e}", path.display()))?;
    let device = fstat(dir.as_fd()).map_err(|e| e.to_string())?.st_dev;
    Ok((dir, device))
}

/// Refuses hard links to files outside these directories. They are checked together, because links between them are harmless.
fn check_trees(paths: &[PathBuf]) -> Result<(), String> {
    let mut links: Links = HashMap::new();
    let mut entries = 0;
    for path in paths {
        let (mut dir, device) = open_dir(path)?;
        walk(&mut dir, device, 0, &mut |_, _, stat| {
            entries += 1;
            if entries > MAX_ENTRIES {
                return Err(format!("more than {MAX_ENTRIES} files"));
            }
            if stat.st_mode & libc::S_IFMT != libc::S_IFDIR && stat.st_nlink > 1 {
                links.entry((stat.st_dev, stat.st_ino)).or_insert((stat.st_nlink, 0)).1 += 1;
            }
            Ok(())
        })?;
    }
    match links.values().filter(|(total, seen)| total != seen).count() {
        0 => Ok(()),
        n => Err(format!("{n} file(s) are hard-linked outside the tree")),
    }
}

fn chown_tree(path: &Path, id: u32) -> Result<(), String> {
    let (uid, gid) = (Uid::from_raw(id), Gid::from_raw(id));
    let (mut dir, device) = open_dir(path)?;
    walk(&mut dir, device, 0, &mut |parent, name, _| {
        fchownat(parent.as_fd(), name, Some(uid), Some(gid), AtFlags::AT_SYMLINK_NOFOLLOW).map_err(|e| format!("cannot change owner of {name:?}: {e}"))
    })?;
    // Only its owner may restrict it without CAP_FOWNER, so root owns it for a moment.
    fchown(dir.as_fd(), Some(Uid::from_raw(0)), Some(Gid::from_raw(0))).map_err(|e| format!("cannot take over tree: {e}"))?;
    fchmod(dir.as_fd(), Mode::S_IRWXU).map_err(|e| format!("cannot restrict tree: {e}"))?;
    fchown(dir.as_fd(), Some(uid), Some(gid)).map_err(|e| format!("cannot change owner of tree: {e}"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::symlink;

    struct Temp(PathBuf);

    impl Temp {
        fn new(name: &str) -> Self {
            let path = std::env::temp_dir().join(format!("forge-launcher-{name}-{}", std::process::id()));
            fs::create_dir_all(path.join("tree")).unwrap();
            Self(path)
        }
    }

    impl Drop for Temp {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    #[test]
    fn accepts_hard_links_that_stay_inside() {
        let temp = Temp::new("inside");
        let tree = temp.0.join("tree");
        fs::create_dir(tree.join("sub")).unwrap();
        fs::write(tree.join("a"), "x").unwrap();
        fs::hard_link(tree.join("a"), tree.join("sub/b")).unwrap();
        check_trees(&[tree]).unwrap();
    }

    #[test]
    fn refuses_hard_links_to_outside_files() {
        let temp = Temp::new("outside");
        fs::write(temp.0.join("victim"), "x").unwrap();
        fs::hard_link(temp.0.join("victim"), temp.0.join("tree/link")).unwrap();
        assert!(check_trees(&[temp.0.join("tree")]).unwrap_err().contains("hard-linked"));
    }

    #[test]
    fn accepts_hard_links_between_checked_trees() {
        let temp = Temp::new("between");
        let (tree, cache) = (temp.0.join("tree"), temp.0.join("cache"));
        fs::create_dir(&cache).unwrap();
        fs::write(cache.join("package"), "x").unwrap();
        fs::hard_link(cache.join("package"), tree.join("package")).unwrap();
        assert!(check_trees(std::slice::from_ref(&tree)).is_err());
        check_trees(&[tree, cache]).unwrap();
    }

    #[test]
    fn does_not_follow_symlinks() {
        let temp = Temp::new("symlink");
        fs::write(temp.0.join("victim"), "x").unwrap();
        fs::hard_link(temp.0.join("victim"), temp.0.join("other")).unwrap();
        symlink(&temp.0, temp.0.join("tree/up")).unwrap();
        check_trees(&[temp.0.join("tree")]).unwrap();
        symlink(temp.0.join("tree"), temp.0.join("alias")).unwrap();
        assert!(check_trees(&[temp.0.join("alias")]).is_err());
    }

    #[test]
    fn refuses_excessive_nesting() {
        let temp = Temp::new("deep");
        let mut path = temp.0.join("tree");
        for _ in 0..=MAX_DEPTH {
            path.push("d");
            fs::create_dir(&path).unwrap();
        }
        assert!(check_trees(&[temp.0.join("tree")]).unwrap_err().contains("nested"));
    }

    #[test]
    fn refuses_a_root_that_others_can_replace() {
        assert!(Trees::open(std::env::temp_dir()).is_err());
    }
}
