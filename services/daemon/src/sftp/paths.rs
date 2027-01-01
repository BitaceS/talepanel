//! Paths an SFTP client sends, mapped into one server's directory.
//!
//! The client sees the server directory as `/`. A path is first normalised
//! lexically (`.` dropped, `..` stops at `/`), then resolved on disk with the
//! same rules as the panel's file API: the result must lie inside the server
//! directory after symlinks are resolved, and the final component is never
//! followed when it is a symlink. With per-server isolation all of this runs
//! with the server's own file permissions (see `userfs`), so even a path
//! raced by the game server cannot reach anything the server could not.

use std::io;
use std::path::{Path, PathBuf};

/// A normalised client path: its components below the server root.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VirtualPath(Vec<String>);

impl VirtualPath {
    /// Normalises `raw`, relative to `/` (the session never changes
    /// directory). Refuses NUL bytes and non-UTF-8 input.
    pub fn parse(raw: &[u8]) -> io::Result<Self> {
        let s = std::str::from_utf8(raw).map_err(|_| invalid("path is not UTF-8"))?;
        if s.contains('\0') {
            return Err(invalid("path contains NUL"));
        }
        let mut parts: Vec<String> = Vec::new();
        for part in s.split('/') {
            match part {
                "" | "." => {}
                ".." => {
                    parts.pop();
                }
                p => parts.push(p.to_string()),
            }
        }
        Ok(Self(parts))
    }

    pub fn is_root(&self) -> bool {
        self.0.is_empty()
    }

    /// The path as the client sees it: `/`, `/mods/a.jar`.
    pub fn display(&self) -> String {
        format!("/{}", self.0.join("/"))
    }

    /// The last component, if any.
    pub fn file_name(&self) -> Option<&str> {
        self.0.last().map(String::as_str)
    }

    fn parent_components(&self) -> &[String] {
        &self.0[..self.0.len().saturating_sub(1)]
    }

    fn join_onto(root: &Path, comps: &[String]) -> PathBuf {
        let mut p = root.to_path_buf();
        for c in comps {
            p.push(c);
        }
        p
    }
}

fn invalid(msg: &str) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidInput, msg.to_string())
}

fn denied(msg: &str) -> io::Error {
    io::Error::new(io::ErrorKind::PermissionDenied, msg.to_string())
}

/// Blocking resolution against a canonical server root. Call from inside
/// `userfs::run_blocking` with the server's identity.
pub struct Resolver<'a> {
    root: &'a Path,
}

impl<'a> Resolver<'a> {
    /// `root` must already be canonical.
    pub fn new(root: &'a Path) -> Self {
        Self { root }
    }

    /// The canonical parent directory of `path` (inside the root) joined
    /// with its last component. The entry itself is not touched, so this is
    /// for operations on the entry (remove, rename, lstat, create). The root
    /// itself has no entry and is refused.
    pub fn entry(&self, path: &VirtualPath) -> io::Result<PathBuf> {
        let name = path
            .file_name()
            .ok_or_else(|| denied("not allowed on the server root"))?;
        let parent = VirtualPath::join_onto(self.root, path.parent_components());
        let parent = parent.canonicalize()?;
        if !parent.starts_with(self.root) {
            return Err(denied("path leaves the server directory"));
        }
        if !std::fs::metadata(&parent)?.is_dir() {
            return Err(io::Error::new(
                io::ErrorKind::NotFound,
                "parent is not a directory",
            ));
        }
        Ok(parent.join(name))
    }

    /// An existing path, symlinks resolved, inside the root. A symlink as
    /// the last component is refused.
    pub fn existing(&self, path: &VirtualPath) -> io::Result<PathBuf> {
        if path.is_root() {
            return Ok(self.root.to_path_buf());
        }
        let entry = self.entry(path)?;
        let md = std::fs::symlink_metadata(&entry)?;
        if md.file_type().is_symlink() {
            return Err(denied("symbolic links are not followed"));
        }
        let canonical = entry.canonicalize()?;
        if !canonical.starts_with(self.root) {
            return Err(denied("path leaves the server directory"));
        }
        Ok(canonical)
    }

    /// A path that may or may not exist yet (create, open with CREATE). An
    /// existing symlink is refused, a missing entry is returned as is.
    pub fn creatable(&self, path: &VirtualPath) -> io::Result<PathBuf> {
        let entry = self.entry(path)?;
        match std::fs::symlink_metadata(&entry) {
            Ok(md) if md.file_type().is_symlink() => Err(denied("symbolic links are not followed")),
            Ok(_) | Err(_) => Ok(entry),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn vp(s: &str) -> VirtualPath {
        VirtualPath::parse(s.as_bytes()).unwrap()
    }

    #[test]
    fn normalises_lexically_and_stops_at_root() {
        assert_eq!(vp("/").display(), "/");
        assert_eq!(vp("").display(), "/");
        assert_eq!(vp(".").display(), "/");
        assert_eq!(vp("mods//a.jar").display(), "/mods/a.jar");
        assert_eq!(vp("/mods/./x/../a.jar").display(), "/mods/a.jar");
        assert_eq!(vp("/../../etc/passwd").display(), "/etc/passwd");
        assert_eq!(vp("../..").display(), "/");
        assert!(vp("/..").is_root());
        assert!(VirtualPath::parse(b"a\0b").is_err());
        assert!(VirtualPath::parse(&[0xff, 0xfe]).is_err());
    }

    fn scratch() -> PathBuf {
        let d = std::env::temp_dir().join(format!("sftp-paths-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(d.join("root/mods")).unwrap();
        std::fs::write(d.join("root/mods/a.jar"), "a").unwrap();
        std::fs::write(d.join("secret.txt"), "s").unwrap();
        d.canonicalize().unwrap()
    }

    #[cfg(unix)]
    #[test]
    fn stays_inside_the_root() {
        let d = scratch();
        let root = d.join("root");
        let r = Resolver::new(&root);

        assert_eq!(r.existing(&vp("/")).unwrap(), root);
        assert_eq!(
            r.existing(&vp("/mods/a.jar")).unwrap(),
            root.join("mods/a.jar")
        );
        // `..` cannot climb out: it is clamped at the root lexically.
        assert_eq!(
            r.existing(&vp("/../root/mods")).unwrap_err().kind(),
            io::ErrorKind::NotFound
        );

        // A symlink to outside, as the last component or in the middle.
        std::os::unix::fs::symlink(d.join("secret.txt"), root.join("leak")).unwrap();
        std::os::unix::fs::symlink(&d, root.join("up")).unwrap();
        assert_eq!(
            r.existing(&vp("/leak")).unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
        assert_eq!(
            r.existing(&vp("/up/secret.txt")).unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
        assert_eq!(
            r.creatable(&vp("/up/new.txt")).unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
        // Writing through a symlink is refused even when it dangles.
        std::os::unix::fs::symlink(d.join("nowhere"), root.join("dangling")).unwrap();
        assert_eq!(
            r.creatable(&vp("/dangling")).unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
        // The link itself can still be removed or renamed: entry() does not
        // follow it.
        assert_eq!(r.entry(&vp("/leak")).unwrap(), root.join("leak"));

        // A symlink to a directory inside the root works in the middle.
        std::os::unix::fs::symlink(root.join("mods"), root.join("m")).unwrap();
        assert_eq!(
            r.existing(&vp("/m/a.jar")).unwrap(),
            root.join("mods/a.jar")
        );

        assert_eq!(
            r.creatable(&vp("/mods/new.jar")).unwrap(),
            root.join("mods/new.jar")
        );
        assert_eq!(
            r.entry(&vp("/")).unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
        assert_eq!(
            r.creatable(&vp("/missing/new.jar")).unwrap_err().kind(),
            io::ErrorKind::NotFound
        );
        // A file used as a directory.
        assert!(r.creatable(&vp("/mods/a.jar/x")).is_err());
        std::fs::remove_dir_all(&d).unwrap();
    }
}
