//! The SFTP subsystem for one session: one server directory, one user.
//!
//! Every operation that touches a path runs through [`userfs::run_blocking`]
//! with the server's identity, and resolves the path with [`Resolver`]. Open
//! files are kept as file descriptors; reads and writes on them use
//! positional I/O and need no path at all.

use std::collections::HashMap;
use std::fs::{File as StdFile, OpenOptions};
use std::io;
use std::os::unix::fs::{DirBuilderExt, FileExt, OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, UNIX_EPOCH};

use russh_sftp::protocol::{
    Attrs, Data, File, FileAttributes, Handle, Name, OpenFlags, Packet, SftpHandle, SftpString,
    Status, StatusCode, Version,
};
use russh_sftp::server::StatusReply;
use tracing::{debug, info};

use super::paths::{Resolver, VirtualPath};
use crate::isolation::ServerIdentity;
use crate::userfs;

/// Largest read answered at once (clients ask for 32-256 KiB).
const MAX_READ: u32 = 256 * 1024;
/// Open handles per session.
const MAX_HANDLES: usize = 256;
/// Entries per READDIR answer.
const DIR_CHUNK: usize = 128;
/// Mode bits a client may set: no setuid/setgid/sticky.
const MODE_MASK: u32 = 0o777;

const POSIX_RENAME: &str = "posix-rename@openssh.com";

enum OpenHandle {
    File(Arc<StdFile>),
    Dir(std::vec::IntoIter<File>),
}

/// SFTP handler for one session.
pub struct ServerFs {
    root: Arc<PathBuf>,
    identity: Option<ServerIdentity>,
    server_id: String,
    user: String,
    handles: HashMap<String, OpenHandle>,
    next_handle: u64,
    initialized: bool,
    bytes_read: u64,
    bytes_written: u64,
}

impl ServerFs {
    /// `root` must be canonical.
    pub fn new(
        root: PathBuf,
        identity: Option<ServerIdentity>,
        server_id: String,
        user: String,
    ) -> Self {
        Self {
            root: Arc::new(root),
            identity,
            server_id,
            user,
            handles: HashMap::new(),
            next_handle: 1,
            initialized: false,
            bytes_read: 0,
            bytes_written: 0,
        }
    }

    /// Runs `f` with the server's file permissions and a resolver for its
    /// directory.
    async fn with_fs<T, F>(&self, f: F) -> Result<T, StatusReply>
    where
        F: FnOnce(&Resolver<'_>) -> io::Result<T> + Send + 'static,
        T: Send + 'static,
    {
        let root = Arc::clone(&self.root);
        userfs::run_blocking(self.identity, move || f(&Resolver::new(&root)))
            .await
            .map_err(io_reply)?
            .map_err(io_reply)
    }

    fn add_handle(&mut self, h: OpenHandle) -> Result<String, StatusReply> {
        if self.handles.len() >= MAX_HANDLES {
            return Err(StatusCode::Failure.with_message("too many open handles"));
        }
        let id = self.next_handle.to_string();
        self.next_handle += 1;
        self.handles.insert(id.clone(), h);
        Ok(id)
    }

    fn file(&self, handle: &SftpHandle) -> Result<Arc<StdFile>, StatusReply> {
        match self.handles.get(handle_key(handle)) {
            Some(OpenHandle::File(f)) => Ok(Arc::clone(f)),
            _ => Err(StatusCode::Failure.with_message("invalid handle")),
        }
    }
}

impl Drop for ServerFs {
    fn drop(&mut self) {
        info!(
            server_id = %self.server_id,
            user = %self.user,
            bytes_read = self.bytes_read,
            bytes_written = self.bytes_written,
            "SFTP session ended"
        );
    }
}

fn handle_key(h: &SftpHandle) -> &str {
    std::str::from_utf8(h.as_bytes()).unwrap_or("")
}

fn vpath(raw: &SftpString) -> Result<VirtualPath, StatusReply> {
    VirtualPath::parse(raw.as_bytes()).map_err(io_reply)
}

/// Maps an I/O error to an SFTP status without host paths in the message.
fn io_reply(e: io::Error) -> StatusReply {
    use io::ErrorKind as K;
    let code = match e.kind() {
        K::NotFound => StatusCode::NoSuchFile,
        K::PermissionDenied => StatusCode::PermissionDenied,
        K::UnexpectedEof => StatusCode::Eof,
        _ => StatusCode::Failure,
    };
    let msg = match e.kind() {
        K::NotFound => "no such file".to_string(),
        K::PermissionDenied => "permission denied".to_string(),
        K::AlreadyExists => "already exists".to_string(),
        K::DirectoryNotEmpty => "directory not empty".to_string(),
        K::IsADirectory => "is a directory".to_string(),
        K::NotADirectory => "not a directory".to_string(),
        K::InvalidInput => e
            .get_ref()
            .map(|m| m.to_string())
            .unwrap_or_else(|| "invalid request".into()),
        K::StorageFull => "no space left on the node".to_string(),
        _ => "operation failed".to_string(),
    };
    code.with_message(msg)
}

fn ok_status(id: u32) -> Status {
    Status {
        id,
        status_code: StatusCode::Ok,
        error_message: "Ok".to_string(),
        language_tag: "en-US".to_string(),
    }
}

/// Attributes for the client: size, mode, times. Owner IDs are server UIDs
/// that mean nothing to the client and are left out.
fn attrs_of(md: &std::fs::Metadata) -> FileAttributes {
    let mut a = FileAttributes::from(md);
    a.uid = None;
    a.gid = None;
    a.user = None;
    a.group = None;
    a
}

/// Applies the settable attributes: size, permission bits, times. Owner
/// changes are ignored.
fn apply_attrs(path: &Path, attrs: &FileAttributes) -> io::Result<()> {
    if let Some(size) = attrs.size {
        let f = OpenOptions::new()
            .write(true)
            .custom_flags(libc::O_NOFOLLOW)
            .open(path)?;
        f.set_len(size)?;
    }
    if let Some(mode) = attrs.permissions {
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(mode & MODE_MASK))?;
    }
    if attrs.mtime.is_some() || attrs.atime.is_some() {
        let f = OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW)
            .open(path)?;
        let mut times = std::fs::FileTimes::new();
        if let Some(m) = attrs.mtime {
            times = times.set_modified(UNIX_EPOCH + Duration::from_secs(m as u64));
        }
        if let Some(a) = attrs.atime {
            times = times.set_accessed(UNIX_EPOCH + Duration::from_secs(a as u64));
        }
        f.set_times(times)?;
    }
    Ok(())
}

fn rename_entry(
    r: &Resolver<'_>,
    from: &VirtualPath,
    to: &VirtualPath,
    overwrite: bool,
) -> io::Result<()> {
    let src = r.entry(from)?;
    let dst = r.entry(to)?;
    std::fs::symlink_metadata(&src)?;
    if std::fs::symlink_metadata(&dst).is_ok() {
        if !overwrite {
            return Err(io::Error::new(io::ErrorKind::AlreadyExists, "exists"));
        }
        // Never replace a directory with posix-rename semantics either.
        if std::fs::symlink_metadata(&dst)?.is_dir() {
            return Err(io::Error::new(
                io::ErrorKind::IsADirectory,
                "is a directory",
            ));
        }
    }
    std::fs::rename(&src, &dst)
}

/// Reads two SSH strings (`u32` length + bytes) from extended request data.
fn two_strings(data: &[u8]) -> Option<(Vec<u8>, Vec<u8>)> {
    fn one(d: &[u8]) -> Option<(&[u8], &[u8])> {
        let len = u32::from_be_bytes(d.get(..4)?.try_into().ok()?) as usize;
        let s = d.get(4..4 + len)?;
        Some((s, &d[4 + len..]))
    }
    let (a, rest) = one(data)?;
    let (b, _) = one(rest)?;
    Some((a.to_vec(), b.to_vec()))
}

impl russh_sftp::server::Handler for ServerFs {
    type Error = StatusReply;

    fn unimplemented(&self) -> Self::Error {
        StatusCode::OpUnsupported.into()
    }

    async fn init(
        &mut self,
        version: u32,
        _extensions: HashMap<String, String>,
    ) -> Result<Version, Self::Error> {
        if self.initialized {
            return Err(StatusCode::ConnectionLost.into());
        }
        self.initialized = true;
        debug!(version, server_id = %self.server_id, "SFTP init");
        let mut v = Version::new();
        v.extensions
            .insert(POSIX_RENAME.to_string(), "1".to_string());
        Ok(v)
    }

    async fn realpath(&mut self, id: u32, path: SftpString) -> Result<Name, Self::Error> {
        let p = vpath(&path)?;
        Ok(Name {
            id,
            files: vec![File::dummy(p.display())],
        })
    }

    async fn stat(&mut self, id: u32, path: SftpString) -> Result<Attrs, Self::Error> {
        let p = vpath(&path)?;
        let attrs = self
            .with_fs(move |r| Ok(attrs_of(&std::fs::metadata(r.existing(&p)?)?)))
            .await?;
        Ok(Attrs { id, attrs })
    }

    async fn lstat(&mut self, id: u32, path: SftpString) -> Result<Attrs, Self::Error> {
        let p = vpath(&path)?;
        let attrs = self
            .with_fs(move |r| {
                let target = if p.is_root() {
                    r.existing(&p)?
                } else {
                    r.entry(&p)?
                };
                Ok(attrs_of(&std::fs::symlink_metadata(target)?))
            })
            .await?;
        Ok(Attrs { id, attrs })
    }

    async fn fstat(&mut self, id: u32, handle: SftpHandle) -> Result<Attrs, Self::Error> {
        let f = self.file(&handle)?;
        let md = tokio::task::spawn_blocking(move || f.metadata())
            .await
            .map_err(|_| StatusReply::from(StatusCode::Failure))?
            .map_err(io_reply)?;
        Ok(Attrs {
            id,
            attrs: attrs_of(&md),
        })
    }

    async fn setstat(
        &mut self,
        id: u32,
        path: SftpString,
        attrs: FileAttributes,
    ) -> Result<Status, Self::Error> {
        let p = vpath(&path)?;
        self.with_fs(move |r| apply_attrs(&r.existing(&p)?, &attrs))
            .await?;
        Ok(ok_status(id))
    }

    async fn fsetstat(
        &mut self,
        id: u32,
        handle: SftpHandle,
        attrs: FileAttributes,
    ) -> Result<Status, Self::Error> {
        let f = self.file(&handle)?;
        tokio::task::spawn_blocking(move || -> io::Result<()> {
            if let Some(size) = attrs.size {
                f.set_len(size)?;
            }
            if let Some(mode) = attrs.permissions {
                f.set_permissions(std::fs::Permissions::from_mode(mode & MODE_MASK))?;
            }
            if attrs.mtime.is_some() || attrs.atime.is_some() {
                let mut times = std::fs::FileTimes::new();
                if let Some(m) = attrs.mtime {
                    times = times.set_modified(UNIX_EPOCH + Duration::from_secs(m as u64));
                }
                if let Some(a) = attrs.atime {
                    times = times.set_accessed(UNIX_EPOCH + Duration::from_secs(a as u64));
                }
                f.set_times(times)?;
            }
            Ok(())
        })
        .await
        .map_err(|_| StatusReply::from(StatusCode::Failure))?
        .map_err(io_reply)?;
        Ok(ok_status(id))
    }

    async fn opendir(&mut self, id: u32, path: SftpString) -> Result<Handle, Self::Error> {
        let p = vpath(&path)?;
        let entries = self
            .with_fs(move |r| {
                let dir = r.existing(&p)?;
                let mut out = Vec::new();
                for entry in std::fs::read_dir(&dir)? {
                    let entry = entry?;
                    // symlink_metadata: list links as links, never follow.
                    let Ok(md) = std::fs::symlink_metadata(entry.path()) else {
                        continue;
                    };
                    let name = entry.file_name().to_string_lossy().into_owned();
                    out.push(File::new(name, attrs_of(&md)));
                }
                Ok(out)
            })
            .await?;
        let handle = self.add_handle(OpenHandle::Dir(entries.into_iter()))?;
        Ok(Handle {
            id,
            handle: handle.into(),
        })
    }

    async fn readdir(&mut self, id: u32, handle: SftpHandle) -> Result<Name, Self::Error> {
        match self.handles.get_mut(handle_key(&handle)) {
            Some(OpenHandle::Dir(it)) => {
                let files: Vec<File> = it.by_ref().take(DIR_CHUNK).collect();
                if files.is_empty() {
                    return Err(StatusCode::Eof.into());
                }
                Ok(Name { id, files })
            }
            _ => Err(StatusCode::Failure.with_message("invalid handle")),
        }
    }

    async fn open(
        &mut self,
        id: u32,
        filename: SftpString,
        pflags: OpenFlags,
        attrs: FileAttributes,
    ) -> Result<Handle, Self::Error> {
        let p = vpath(&filename)?;
        let create = pflags.contains(OpenFlags::CREATE);
        let file = self
            .with_fs(move |r| {
                let path = if create {
                    r.creatable(&p)?
                } else {
                    r.existing(&p)?
                };
                let mut opts: OpenOptions = pflags.into();
                if !pflags.contains(OpenFlags::READ) && !pflags.contains(OpenFlags::WRITE) {
                    opts.read(true);
                }
                let mode = attrs.permissions.map(|m| m & MODE_MASK).unwrap_or(0o644);
                opts.mode(mode).custom_flags(libc::O_NOFOLLOW);
                let f = opts.open(&path)?;
                if !f.metadata()?.is_file() {
                    return Err(io::Error::new(io::ErrorKind::IsADirectory, "not a file"));
                }
                Ok(f)
            })
            .await?;
        let handle = self.add_handle(OpenHandle::File(Arc::new(file)))?;
        Ok(Handle {
            id,
            handle: handle.into(),
        })
    }

    async fn close(&mut self, id: u32, handle: SftpHandle) -> Result<Status, Self::Error> {
        match self.handles.remove(handle_key(&handle)) {
            Some(_) => Ok(ok_status(id)),
            None => Err(StatusCode::Failure.with_message("invalid handle")),
        }
    }

    async fn read(
        &mut self,
        id: u32,
        handle: SftpHandle,
        offset: u64,
        len: u32,
    ) -> Result<Data, Self::Error> {
        let f = self.file(&handle)?;
        let len = len.min(MAX_READ) as usize;
        let data = tokio::task::spawn_blocking(move || -> io::Result<Vec<u8>> {
            let mut buf = vec![0u8; len];
            let mut filled = 0;
            while filled < len {
                match f.read_at(&mut buf[filled..], offset + filled as u64) {
                    Ok(0) => break,
                    Ok(n) => filled += n,
                    Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
                    Err(e) => return Err(e),
                }
            }
            buf.truncate(filled);
            Ok(buf)
        })
        .await
        .map_err(|_| StatusReply::from(StatusCode::Failure))?
        .map_err(io_reply)?;
        if data.is_empty() && len > 0 {
            return Err(StatusCode::Eof.into());
        }
        self.bytes_read += data.len() as u64;
        Ok(Data { id, data })
    }

    async fn write(
        &mut self,
        id: u32,
        handle: SftpHandle,
        offset: u64,
        data: Vec<u8>,
    ) -> Result<Status, Self::Error> {
        let f = self.file(&handle)?;
        let n = data.len() as u64;
        tokio::task::spawn_blocking(move || f.write_all_at(&data, offset))
            .await
            .map_err(|_| StatusReply::from(StatusCode::Failure))?
            .map_err(io_reply)?;
        self.bytes_written += n;
        Ok(ok_status(id))
    }

    async fn remove(&mut self, id: u32, filename: SftpString) -> Result<Status, Self::Error> {
        let p = vpath(&filename)?;
        self.with_fs(move |r| {
            let entry = r.entry(&p)?;
            if std::fs::symlink_metadata(&entry)?.is_dir() {
                return Err(io::Error::new(
                    io::ErrorKind::IsADirectory,
                    "is a directory",
                ));
            }
            std::fs::remove_file(entry)
        })
        .await?;
        Ok(ok_status(id))
    }

    async fn mkdir(
        &mut self,
        id: u32,
        path: SftpString,
        attrs: FileAttributes,
    ) -> Result<Status, Self::Error> {
        let p = vpath(&path)?;
        self.with_fs(move |r| {
            let entry = r.creatable(&p)?;
            let mode = attrs.permissions.map(|m| m & MODE_MASK).unwrap_or(0o755);
            std::fs::DirBuilder::new().mode(mode).create(entry)
        })
        .await?;
        Ok(ok_status(id))
    }

    async fn rmdir(&mut self, id: u32, path: SftpString) -> Result<Status, Self::Error> {
        let p = vpath(&path)?;
        self.with_fs(move |r| std::fs::remove_dir(r.entry(&p)?))
            .await?;
        Ok(ok_status(id))
    }

    async fn rename(
        &mut self,
        id: u32,
        oldpath: SftpString,
        newpath: SftpString,
    ) -> Result<Status, Self::Error> {
        let (from, to) = (vpath(&oldpath)?, vpath(&newpath)?);
        self.with_fs(move |r| rename_entry(r, &from, &to, false))
            .await?;
        Ok(ok_status(id))
    }

    async fn readlink(&mut self, _id: u32, _path: SftpString) -> Result<Name, Self::Error> {
        // Link targets are host paths; they are not shown.
        Err(StatusCode::OpUnsupported.with_message("symbolic links are not supported"))
    }

    async fn symlink(
        &mut self,
        _id: u32,
        _linkpath: SftpString,
        _targetpath: SftpString,
    ) -> Result<Status, Self::Error> {
        Err(StatusCode::PermissionDenied.with_message("symbolic links are not supported"))
    }

    async fn extended(
        &mut self,
        id: u32,
        request: String,
        data: Vec<u8>,
    ) -> Result<Packet, Self::Error> {
        if request != POSIX_RENAME {
            return Err(StatusCode::OpUnsupported.into());
        }
        let (a, b) = two_strings(&data).ok_or_else(|| StatusReply::from(StatusCode::BadMessage))?;
        let from = VirtualPath::parse(&a).map_err(io_reply)?;
        let to = VirtualPath::parse(&b).map_err(io_reply)?;
        self.with_fs(move |r| rename_entry(r, &from, &to, true))
            .await?;
        Ok(Packet::Status(ok_status(id)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use russh_sftp::server::Handler;

    fn scratch() -> PathBuf {
        let d = std::env::temp_dir().join(format!("sftp-fs-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(d.join("root/mods")).unwrap();
        std::fs::write(d.join("root/mods/a.jar"), "hello").unwrap();
        std::fs::write(d.join("outside.txt"), "secret").unwrap();
        d.canonicalize().unwrap()
    }

    fn s(p: &str) -> SftpString {
        SftpString::from(p.to_string())
    }

    fn h(handle: &Handle) -> SftpHandle {
        handle.handle.clone()
    }

    #[tokio::test]
    async fn file_round_trip_inside_the_root() {
        let d = scratch();
        let mut fs = ServerFs::new(d.join("root"), None, "srv".into(), "u".into());
        fs.init(3, HashMap::new()).await.unwrap();
        assert!(fs.init(3, HashMap::new()).await.is_err(), "second init");

        // Write a new file, read it back.
        let w = fs
            .open(
                1,
                s("/world/../new.txt"),
                OpenFlags::WRITE | OpenFlags::CREATE | OpenFlags::TRUNCATE,
                FileAttributes::default(),
            )
            .await
            .unwrap();
        fs.write(2, h(&w), 0, b"abc".to_vec()).await.unwrap();
        fs.write(3, h(&w), 3, b"def".to_vec()).await.unwrap();
        fs.close(4, h(&w)).await.unwrap();
        assert_eq!(std::fs::read(d.join("root/new.txt")).unwrap(), b"abcdef");

        let r = fs
            .open(5, s("new.txt"), OpenFlags::READ, FileAttributes::default())
            .await
            .unwrap();
        assert_eq!(fs.read(6, h(&r), 2, 100).await.unwrap().data, b"cdef");
        let eof = fs.read(7, h(&r), 6, 100).await.unwrap_err();
        assert_eq!(eof.status_code, StatusCode::Eof);
        fs.close(8, h(&r)).await.unwrap();

        // Listing.
        let dir = fs.opendir(9, s("/")).await.unwrap();
        let names: Vec<String> = fs
            .readdir(10, h(&dir))
            .await
            .unwrap()
            .files
            .into_iter()
            .map(|f| f.filename.to_string())
            .collect();
        assert!(names.contains(&"mods".to_string()) && names.contains(&"new.txt".to_string()));
        assert_eq!(
            fs.readdir(11, h(&dir)).await.unwrap_err().status_code,
            StatusCode::Eof
        );

        // mkdir, rename (no overwrite), posix-rename (overwrite), remove, rmdir.
        fs.mkdir(12, s("/backup"), FileAttributes::default())
            .await
            .unwrap();
        fs.rename(13, s("/new.txt"), s("/backup/b.txt"))
            .await
            .unwrap();
        std::fs::write(d.join("root/c.txt"), "c").unwrap();
        assert!(fs
            .rename(14, s("/c.txt"), s("/backup/b.txt"))
            .await
            .is_err());
        let mut data = Vec::new();
        for p in ["/c.txt", "/backup/b.txt"] {
            data.extend_from_slice(&(p.len() as u32).to_be_bytes());
            data.extend_from_slice(p.as_bytes());
        }
        fs.extended(15, POSIX_RENAME.into(), data).await.unwrap();
        assert_eq!(std::fs::read(d.join("root/backup/b.txt")).unwrap(), b"c");
        assert!(fs.rmdir(16, s("/backup")).await.is_err(), "not empty");
        fs.remove(17, s("/backup/b.txt")).await.unwrap();
        fs.rmdir(18, s("/backup")).await.unwrap();

        // The root itself cannot be removed or renamed.
        assert!(fs.rmdir(19, s("/")).await.is_err());
        assert!(fs.rename(20, s("/"), s("/x")).await.is_err());
        assert!(
            fs.remove(21, s("/mods")).await.is_err(),
            "remove on a directory"
        );

        // setstat: size and mtime.
        fs.setstat(
            22,
            s("/mods/a.jar"),
            FileAttributes {
                size: Some(2),
                mtime: Some(1_000_000),
                ..Default::default()
            },
        )
        .await
        .unwrap();
        let st = fs.stat(23, s("/mods/a.jar")).await.unwrap().attrs;
        assert_eq!(
            (st.size, st.mtime, st.uid),
            (Some(2), Some(1_000_000), None)
        );
        std::fs::remove_dir_all(&d).unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn symlinks_lead_nowhere() {
        let d = scratch();
        let root = d.join("root");
        std::os::unix::fs::symlink(d.join("outside.txt"), root.join("leak")).unwrap();
        std::os::unix::fs::symlink(&d, root.join("up")).unwrap();
        let mut fs = ServerFs::new(root.clone(), None, "srv".into(), "u".into());

        for p in ["/leak", "/up/outside.txt"] {
            let e = fs
                .open(1, s(p), OpenFlags::READ, FileAttributes::default())
                .await
                .unwrap_err();
            assert_eq!(e.status_code, StatusCode::PermissionDenied, "{p}");
        }
        let e = fs
            .open(
                2,
                s("/leak"),
                OpenFlags::WRITE | OpenFlags::CREATE | OpenFlags::TRUNCATE,
                FileAttributes::default(),
            )
            .await
            .unwrap_err();
        assert_eq!(e.status_code, StatusCode::PermissionDenied);
        assert_eq!(std::fs::read(d.join("outside.txt")).unwrap(), b"secret");
        assert!(fs.opendir(3, s("/up")).await.is_err());
        assert!(fs
            .setstat(
                4,
                s("/leak"),
                FileAttributes {
                    size: Some(0),
                    ..Default::default()
                }
            )
            .await
            .is_err());
        assert!(fs.symlink(5, s("/l2"), s("/etc/passwd")).await.is_err());
        assert!(fs.readlink(6, s("/leak")).await.is_err());
        // lstat shows the link as a link without following it.
        assert!(fs.lstat(7, s("/leak")).await.unwrap().attrs.is_symlink());
        // Removing the link removes only the link.
        fs.remove(8, s("/leak")).await.unwrap();
        assert!(d.join("outside.txt").exists());
        std::fs::remove_dir_all(&d).unwrap();
    }

    /// With isolation the session works with the server's file identity:
    /// new files belong to the server, and a root-only file inside the
    /// directory stays closed although the daemon itself is root.
    #[tokio::test]
    async fn isolation_uses_the_server_identity() {
        use std::os::unix::fs::MetadataExt;
        if unsafe { libc::geteuid() } != 0 {
            return;
        }
        const ID: ServerIdentity = ServerIdentity {
            uid: 2_100_001,
            gid: 2_100_001,
        };
        let d = scratch();
        let root = d.join("root");
        for p in [root.clone(), root.join("mods"), root.join("mods/a.jar")] {
            std::os::unix::fs::chown(&p, Some(ID.uid), Some(ID.gid)).unwrap();
        }
        std::fs::set_permissions(&d, std::fs::Permissions::from_mode(0o711)).unwrap();
        std::fs::write(root.join("root-only.txt"), "r").unwrap();
        std::fs::set_permissions(
            root.join("root-only.txt"),
            std::fs::Permissions::from_mode(0o600),
        )
        .unwrap();

        let mut fs = ServerFs::new(root.clone(), Some(ID), "srv".into(), "u".into());
        let w = fs
            .open(
                1,
                s("/new.txt"),
                OpenFlags::WRITE | OpenFlags::CREATE,
                FileAttributes::default(),
            )
            .await
            .unwrap();
        fs.write(2, h(&w), 0, b"x".to_vec()).await.unwrap();
        fs.close(3, h(&w)).await.unwrap();
        assert_eq!(
            std::fs::metadata(root.join("new.txt")).unwrap().uid(),
            ID.uid
        );
        fs.mkdir(4, s("/dir"), FileAttributes::default())
            .await
            .unwrap();
        assert_eq!(std::fs::metadata(root.join("dir")).unwrap().uid(), ID.uid);

        let e = fs
            .open(
                5,
                s("/root-only.txt"),
                OpenFlags::READ,
                FileAttributes::default(),
            )
            .await
            .unwrap_err();
        assert_eq!(e.status_code, StatusCode::PermissionDenied);
        std::fs::remove_dir_all(&d).unwrap();
    }

    #[test]
    fn reads_two_ssh_strings() {
        let mut v = Vec::new();
        for p in ["ab", "c"] {
            v.extend_from_slice(&(p.len() as u32).to_be_bytes());
            v.extend_from_slice(p.as_bytes());
        }
        assert_eq!(two_strings(&v), Some((b"ab".to_vec(), b"c".to_vec())));
        assert_eq!(two_strings(&v[..5]), None);
        assert_eq!(two_strings(&[0, 0, 0, 9, 1]), None);
    }
}
