//! SFTP access to server directories.
//!
//! The node runs an SSH server that offers only the `sftp` subsystem: no
//! shell, no exec, no port forwarding. Users sign in as
//! `<panel username>.<first 8 characters of the server ID>` with an SSH key
//! or their SFTP password; the daemon decides nothing itself and asks the
//! panel (`POST /nodes/:id/sftp/auth`) for every attempt. An accepted session
//! sees the server's directory as `/` and works with the server's own file
//! permissions (see `fs.rs`, `paths.rs`, `userfs`). While a session is open
//! the daemon asks the panel again every minute and ends it when the user
//! lost access.

mod fs;
mod paths;

use std::collections::HashMap;
use std::net::{IpAddr, SocketAddr};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::{Context, Result};
use russh::keys::ssh_key::private::{Ed25519Keypair, KeypairData};
use russh::keys::ssh_key::LineEnding;
use russh::keys::{HashAlg, PrivateKey};
use russh::server::{Auth, ChannelOpenHandle, Msg, PublicKeyOffer, Session, VerifiedPublicKey};
use russh::{Channel, ChannelId, MethodKind, MethodSet};
use serde::{Deserialize, Serialize};
use tokio::net::TcpListener;
use tokio::sync::{broadcast, OwnedSemaphorePermit, Semaphore};
use tracing::{debug, info, warn};

use crate::api_client::{ApiClient, SftpAuthRequest, SftpGrant, SftpSessionCheck};
use crate::isolation::Isolation;

/// Host key file in the data root.
const HOST_KEY_FILE: &str = "sftp_host_ed25519_key";
/// Concurrent connections on the node, and per client address.
const MAX_CONNECTIONS: usize = 128;
const MAX_PER_IP: usize = 16;
/// A connection must sign in within this time.
const LOGIN_GRACE: Duration = Duration::from_secs(60);
/// How often an open session is checked with the panel.
const SESSION_CHECK_EVERY: Duration = Duration::from_secs(60);
/// Session channels per connection (clients open one).
const MAX_CHANNELS: usize = 4;

/// What the heartbeat reports about the SFTP server.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Status {
    pub enabled: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub port: Option<u16>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub host_key_fingerprint: Option<String>,
}

impl Status {
    pub fn disabled() -> Self {
        Self {
            enabled: false,
            port: None,
            host_key_fingerprint: None,
        }
    }
}

/// Everything a connection needs.
struct Shared {
    api: Arc<ApiClient>,
    isolation: Arc<Isolation>,
    servers_dir: PathBuf,
    per_ip: Mutex<HashMap<IpAddr, usize>>,
}

/// Loads the node's host key from `data_root`, or creates one (Ed25519,
/// mode 0600) on first start.
pub fn load_or_create_host_key(data_root: &Path) -> Result<PrivateKey> {
    let path = data_root.join(HOST_KEY_FILE);
    match std::fs::read_to_string(&path) {
        Ok(pem) => {
            return PrivateKey::from_openssh(pem.trim())
                .with_context(|| format!("reading SFTP host key {}", path.display()));
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e).with_context(|| format!("reading {}", path.display())),
    }
    let mut seed = [0u8; 32];
    getrandom::getrandom(&mut seed).map_err(|e| anyhow::anyhow!("random: {e}"))?;
    let key = PrivateKey::new(
        KeypairData::Ed25519(Ed25519Keypair::from_seed(&seed)),
        "taledaemon-sftp",
    )
    .context("building SFTP host key")?;
    let pem = key
        .to_openssh(LineEnding::LF)
        .context("encoding SFTP host key")?;
    write_private(&path, pem.as_bytes())
        .with_context(|| format!("writing SFTP host key {}", path.display()))?;
    info!(path = %path.display(), "Created the SFTP host key");
    Ok(key)
}

fn write_private(path: &Path, data: &[u8]) -> std::io::Result<()> {
    use std::io::Write;
    use std::os::unix::fs::OpenOptionsExt;
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let tmp = path.with_extension("tmp");
    let _ = std::fs::remove_file(&tmp);
    let mut f = std::fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(&tmp)?;
    f.write_all(data)?;
    f.sync_all()?;
    std::fs::rename(&tmp, path)
}

/// OpenSSH style fingerprint (`SHA256:...`) of the host key.
pub fn fingerprint(key: &PrivateKey) -> String {
    key.public_key().fingerprint(HashAlg::Sha256).to_string()
}

/// Binds the SFTP port. Done before the heartbeat reports it.
pub async fn bind(port: u16) -> Result<TcpListener> {
    let addr = SocketAddr::from(([0, 0, 0, 0], port));
    TcpListener::bind(addr)
        .await
        .with_context(|| format!("binding the SFTP port {addr}"))
}

fn ssh_config(host_key: PrivateKey) -> russh::server::Config {
    russh::server::Config {
        server_id: russh::SshId::Standard("SSH-2.0-TaleDaemon".into()),
        methods: MethodSet::from(&[MethodKind::PublicKey, MethodKind::Password][..]),
        // Every refusal takes the same time; the first "none" probe is free.
        auth_rejection_time: Duration::from_secs(2),
        auth_rejection_time_initial: Some(Duration::from_millis(0)),
        max_auth_attempts: 6,
        keys: vec![host_key],
        inactivity_timeout: Some(Duration::from_secs(30 * 60)),
        keepalive_interval: Some(Duration::from_secs(60)),
        keepalive_max: 3,
        nodelay: true,
        ..Default::default()
    }
}

/// Accepts SFTP connections until shutdown.
pub async fn serve(
    listener: TcpListener,
    host_key: PrivateKey,
    api: Arc<ApiClient>,
    isolation: Arc<Isolation>,
    servers_dir: PathBuf,
    mut shutdown: broadcast::Receiver<()>,
) {
    let config = Arc::new(ssh_config(host_key));
    let shared = Arc::new(Shared {
        api,
        isolation,
        servers_dir,
        per_ip: Mutex::new(HashMap::new()),
    });
    let slots = Arc::new(Semaphore::new(MAX_CONNECTIONS));
    loop {
        let (stream, peer) = tokio::select! {
            r = listener.accept() => match r {
                Ok(v) => v,
                Err(e) => {
                    warn!(error = %e, "SFTP accept failed");
                    tokio::time::sleep(Duration::from_millis(200)).await;
                    continue;
                }
            },
            _ = shutdown.recv() => {
                info!("SFTP server stopping");
                return;
            }
        };
        let Ok(slot) = Arc::clone(&slots).try_acquire_owned() else {
            debug!(%peer, "SFTP: too many connections, refusing");
            continue;
        };
        let Some(ip_slot) = IpSlot::take(&shared, peer.ip()) else {
            debug!(%peer, "SFTP: too many connections from this address, refusing");
            continue;
        };
        let _ = stream.set_nodelay(true);
        let config = Arc::clone(&config);
        let shared = Arc::clone(&shared);
        tokio::spawn(async move {
            run_connection(config, shared, stream, peer, slot, ip_slot).await;
        });
    }
}

/// One slot of an address's connection budget, given back on drop.
struct IpSlot {
    shared: Arc<Shared>,
    ip: IpAddr,
}

impl IpSlot {
    fn take(shared: &Arc<Shared>, ip: IpAddr) -> Option<Self> {
        let mut map = shared.per_ip.lock().unwrap_or_else(|e| e.into_inner());
        let n = map.entry(ip).or_insert(0);
        if *n >= MAX_PER_IP {
            return None;
        }
        *n += 1;
        Some(Self {
            shared: Arc::clone(shared),
            ip,
        })
    }
}

impl Drop for IpSlot {
    fn drop(&mut self) {
        let mut map = self.shared.per_ip.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(n) = map.get_mut(&self.ip) {
            *n -= 1;
            if *n == 0 {
                map.remove(&self.ip);
            }
        }
    }
}

async fn run_connection(
    config: Arc<russh::server::Config>,
    shared: Arc<Shared>,
    stream: tokio::net::TcpStream,
    peer: SocketAddr,
    _slot: OwnedSemaphorePermit,
    _ip_slot: IpSlot,
) {
    let authed = Arc::new(AtomicBool::new(false));
    let conn = Connection {
        shared,
        peer,
        authed: Arc::clone(&authed),
        grant: None,
        channels: HashMap::new(),
        checker: None,
    };
    let (handle, session) = match russh::server::start_stream(config, stream, conn).await {
        Ok(v) => v,
        Err(e) => {
            debug!(%peer, error = %e, "SFTP handshake failed");
            return;
        }
    };
    // Unauthenticated connections do not get to linger.
    let grace = tokio::spawn(async move {
        tokio::time::sleep(LOGIN_GRACE).await;
        if !authed.load(Ordering::SeqCst) {
            let _ = handle
                .disconnect(
                    russh::Disconnect::ByApplication,
                    "login timed out".into(),
                    "en".into(),
                )
                .await;
        }
    });
    if let Err(e) = session.await {
        debug!(%peer, error = %e, "SFTP connection closed with an error");
    }
    grace.abort();
}

/// One SSH connection.
struct Connection {
    shared: Arc<Shared>,
    peer: SocketAddr,
    authed: Arc<AtomicBool>,
    grant: Option<SftpGrant>,
    channels: HashMap<ChannelId, Channel<Msg>>,
    checker: Option<tokio::task::JoinHandle<()>>,
}

impl Drop for Connection {
    fn drop(&mut self) {
        if let Some(c) = self.checker.take() {
            c.abort();
        }
    }
}

impl Connection {
    async fn check(
        &mut self,
        user: &str,
        method: &str,
        password: Option<&str>,
        key: Option<String>,
    ) -> Auth {
        if self.grant.is_some() || user.len() > 128 {
            return Auth::reject();
        }
        let req = SftpAuthRequest {
            username: user.to_string(),
            method: method.to_string(),
            password: password.map(str::to_string),
            public_key: key,
            remote_ip: Some(self.peer.ip().to_string()),
        };
        match self.shared.api.sftp_auth(&req).await {
            Ok(Some(grant)) => {
                info!(peer = %self.peer, user = %grant.username, server_id = %grant.server_id,
                    method, "SFTP login");
                self.grant = Some(grant);
                Auth::Accept
            }
            Ok(None) => {
                info!(peer = %self.peer, user, method, "SFTP login refused");
                Auth::reject()
            }
            Err(e) => {
                warn!(peer = %self.peer, error = %format!("{e:#}"), "SFTP login check failed");
                Auth::reject()
            }
        }
    }

    /// Starts the SFTP subsystem on `channel`.
    async fn start_sftp(&mut self, channel_id: ChannelId, session: &mut Session) -> Result<()> {
        let (Some(grant), Some(channel)) = (self.grant.clone(), self.channels.remove(&channel_id))
        else {
            session.channel_failure(channel_id)?;
            return Ok(());
        };
        let server_id = grant.server_id.clone();
        if !crate::http_server::valid_server_id(&server_id) {
            session.channel_failure(channel_id)?;
            return Ok(());
        }
        let identity = self
            .shared
            .isolation
            .identity_for(&server_id)
            .await
            .context("server identity")?;
        let dir = self.shared.servers_dir.join(&server_id);
        if identity.is_none() {
            tokio::fs::create_dir_all(&dir)
                .await
                .context("creating the server directory")?;
        }
        let root = tokio::fs::canonicalize(&dir)
            .await
            .context("resolving the server directory")?;
        session.channel_success(channel_id)?;
        let fs = fs::ServerFs::new(root, identity, server_id, grant.username);
        russh_sftp::server::run(channel.into_stream(), fs).await;
        Ok(())
    }
}

impl russh::server::Handler for Connection {
    type Error = anyhow::Error;

    async fn auth_password(&mut self, user: &str, password: &str) -> Result<Auth, Self::Error> {
        Ok(self.check(user, "password", Some(password), None).await)
    }

    async fn auth_publickey_offered(
        &mut self,
        _user: &str,
        _offer: PublicKeyOffer<'_>,
    ) -> Result<Auth, Self::Error> {
        // Let the client prove it holds the key; the panel decides after.
        Ok(Auth::Accept)
    }

    async fn auth_publickey(
        &mut self,
        user: &str,
        key: VerifiedPublicKey<'_>,
    ) -> Result<Auth, Self::Error> {
        let Ok(openssh) = key.public_key.to_openssh() else {
            return Ok(Auth::reject());
        };
        Ok(self.check(user, "publickey", None, Some(openssh)).await)
    }

    async fn auth_succeeded(&mut self, session: &mut Session) -> Result<(), Self::Error> {
        self.authed.store(true, Ordering::SeqCst);
        let Some(grant) = self.grant.clone() else {
            return Ok(());
        };
        let api = Arc::clone(&self.shared.api);
        let handle = session.handle();
        let peer = self.peer;
        self.checker = Some(tokio::spawn(async move {
            let check = SftpSessionCheck {
                user_id: grant.user_id.clone(),
                server_id: grant.server_id.clone(),
                credential: grant.credential.clone(),
            };
            let mut tick = tokio::time::interval(SESSION_CHECK_EVERY);
            tick.tick().await;
            loop {
                tick.tick().await;
                match api.sftp_session_check(&check).await {
                    Ok(true) => {}
                    Ok(false) => {
                        info!(%peer, user = %grant.username, server_id = %grant.server_id,
                            "SFTP access withdrawn; closing the session");
                        let _ = handle
                            .disconnect(
                                russh::Disconnect::ByApplication,
                                "access to this server was withdrawn".into(),
                                "en".into(),
                            )
                            .await;
                        return;
                    }
                    // The panel is unreachable: keep the session, ask again.
                    Err(e) => debug!(error = %format!("{e:#}"), "SFTP session check failed"),
                }
            }
        }));
        Ok(())
    }

    async fn channel_open_session(
        &mut self,
        channel: Channel<Msg>,
        reply: ChannelOpenHandle,
        _session: &mut Session,
    ) -> Result<(), Self::Error> {
        if self.grant.is_none() || self.channels.len() >= MAX_CHANNELS {
            return Ok(()); // dropping `reply` rejects the channel
        }
        self.channels.insert(channel.id(), channel);
        reply.accept().await;
        Ok(())
    }

    async fn subsystem_request(
        &mut self,
        channel: ChannelId,
        name: &str,
        session: &mut Session,
    ) -> Result<(), Self::Error> {
        if name != "sftp" {
            session.channel_failure(channel)?;
            return Ok(());
        }
        if let Err(e) = self.start_sftp(channel, session).await {
            warn!(peer = %self.peer, error = %format!("{e:#}"), "Could not start SFTP");
            session.channel_failure(channel)?;
        }
        Ok(())
    }

    async fn exec_request(
        &mut self,
        channel: ChannelId,
        _data: &[u8],
        session: &mut Session,
    ) -> Result<(), Self::Error> {
        session.channel_failure(channel)?;
        Ok(())
    }

    async fn shell_request(
        &mut self,
        channel: ChannelId,
        session: &mut Session,
    ) -> Result<(), Self::Error> {
        session.channel_failure(channel)?;
        Ok(())
    }

    async fn channel_eof(
        &mut self,
        channel: ChannelId,
        session: &mut Session,
    ) -> Result<(), Self::Error> {
        session.close(channel)?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn host_key_is_created_once_and_kept_private() {
        use std::os::unix::fs::PermissionsExt;
        let d = std::env::temp_dir().join(format!("sftp-key-{}", uuid::Uuid::new_v4()));
        let a = load_or_create_host_key(&d).unwrap();
        let b = load_or_create_host_key(&d).unwrap();
        assert_eq!(fingerprint(&a), fingerprint(&b));
        assert!(fingerprint(&a).starts_with("SHA256:"));
        let mode = std::fs::metadata(d.join(HOST_KEY_FILE))
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600);
        std::fs::remove_dir_all(&d).unwrap();
    }

    #[test]
    fn status_serialises_for_the_heartbeat() {
        let s = Status {
            enabled: true,
            port: Some(2022),
            host_key_fingerprint: Some("SHA256:x".into()),
        };
        assert_eq!(
            serde_json::to_value(&s).unwrap(),
            serde_json::json!({"enabled": true, "port": 2022, "host_key_fingerprint": "SHA256:x"})
        );
        assert_eq!(
            serde_json::to_value(Status::disabled()).unwrap(),
            serde_json::json!({"enabled": false})
        );
    }
}
