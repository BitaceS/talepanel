mod api_client;
mod backup_crypto;
mod cert_renewal;
mod command_poller;
mod config;
mod downloader;
mod heartbeat;
mod http_server;
mod isolation;
mod machine_id;
mod net_monitor;
mod pki;
mod plugin_scanner;
mod process;
mod rclone;
mod sandbox;
mod sftp;
mod sysmetrics;
mod userfs;

use std::net::SocketAddr;
use std::sync::Arc;

use anyhow::{Context, Result};
use tokio::sync::broadcast;
use tracing::{error, info, warn};
use tracing_subscriber::EnvFilter;

use api_client::{ApiClient, CsrUnsupported, HeartbeatMetrics, NodeRegistration};
use config::Config;
use http_server::AppState;
use pki::LoadedPki;
use process::ProcessManager;

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

#[tokio::main]
async fn main() -> Result<()> {
    // ── 1. Load config ──────────────────────────────────────────────────────
    //
    // Priority: /etc/taledaemon/config.toml → ./config.toml → env vars.
    // A minimal subscriber is scoped to config loading so that any errors
    // during loading are visible. It must not be installed globally, or the
    // configured subscriber below could never replace it.
    let config = tracing::subscriber::with_default(bootstrap_subscriber(), Config::load)
        .context("Failed to load configuration")?;
    let config = Arc::new(config);

    // ── 2. Reinitialise tracing with the configured log level & format ──────
    init_tracing(&config);

    // Hytale derives the key for its encrypted auth store (auth.enc) from the
    // machine-id; container images have none, so persisted logins fail.
    #[cfg(target_os = "linux")]
    if let Err(e) = machine_id::ensure_machine_id(
        std::path::Path::new("/etc/machine-id"),
        &std::path::Path::new(&config.daemon.data_root).join("machine-id"),
    ) {
        warn!(error = %e, "Could not provide a machine-id; Hytale /auth logins will not persist");
    }

    info!(
        node_id = %config.daemon.node_id,
        api_url = %config.daemon.api_url,
        env     = %config.daemon.env,
        version = env!("CARGO_PKG_VERSION"),
        "TaleDaemon starting"
    );

    // ── 3. Construct shared services ────────────────────────────────────────
    let api_client = Arc::new(ApiClient::new(
        &config.daemon.api_url,
        &config.daemon.node_token,
        &config.daemon.node_id,
        config.daemon.insecure_tls,
    ));

    // Per-server isolation: every game server under its own UID. A setting
    // that cannot be honoured (uid requested but not root, bad UID base) is
    // fatal rather than silently running servers as root.
    let mut isolation =
        isolation::Isolation::from_config(&config).context("Per-server isolation")?;
    // Step 2: system call filter and network rules for server UIDs.
    let sandbox = sandbox::Sandbox::setup(
        sandbox::parse_mode(&config.daemon.server_sandbox)?,
        isolation.is_enabled(),
        isolation.uid_range(),
    )
    .await
    .context("Per-server sandbox")?;
    isolation.set_sandbox(sandbox);
    let isolation = Arc::new(isolation);
    if isolation.is_enabled() {
        isolation.secure_node_layout(&[
            std::path::Path::new(&config.daemon.pki_dir),
            std::path::Path::new("/etc/taledaemon/config.toml"),
        ]);
        // In the background: a node with large worlds should not wait for
        // the walk before it registers. A server started meanwhile takes the
        // same per-server lock, so it is still prepared correctly.
        let sweep = Arc::clone(&isolation);
        tokio::spawn(async move { sweep.claim_all().await });
    } else if config.is_production() {
        warn!(
            "Per-server isolation is OFF: every game server runs as the daemon's user and can \
             read the node token, the node's TLS key and the other servers' files"
        );
    }

    let process_manager = ProcessManager::new(
        Arc::clone(&api_client),
        Arc::clone(&config),
        Arc::clone(&isolation),
    );

    // ── 4. Register this node with the TalePanel API ────────────────────────
    //
    // The daemon is enrolled into the panel via /nodes/enroll (new flow),
    // which inserts the nodes row with the correct token_hash and hardware
    // specs.  Heartbeats keep the row current.  On dev panels we still
    // refresh specs by calling the legacy self-register path; on production
    // it returns 410 which we treat as a no-op.
    if config.daemon.env == "development" {
        let node_info = build_node_registration(&config);
        if let Err(e) = api_client.register(node_info).await {
            warn!("Dev self-register failed (non-fatal): {}", e);
        } else {
            info!("Node specs refreshed via legacy /register (dev only)");
        }
    }

    // ── 4b. Node PKI bootstrap (mTLS) ───────────────────────────────────────
    //
    // `pki` is Some only if the listener below really serves TLS with it; the
    // heartbeat advertises mTLS readiness from this, never from intent.
    let listen_addr: SocketAddr = format!("0.0.0.0:{}", config.daemon.listen_port)
        .parse()
        .context("Invalid listen address")?;

    let pki = match bootstrap_pki(&config, &api_client).await {
        Ok(p) => Some(p),
        Err(e) if config.daemon.require_mtls => {
            error!(error = %e, "FATAL: mTLS bootstrap failed and require_mtls is set; exiting");
            std::process::exit(1);
        }
        Err(e) => {
            error!(error = %e, "mTLS bootstrap failed; serving legacy plaintext until next restart");
            None
        }
    };
    // Bind before the heartbeat starts: mTLS is advertised only once the
    // listener is really up (a bind failure is fatal, before any advert).
    let listener = http_server::bind_listener(listen_addr).await?;
    // The listener's TLS acceptor and the renewal runtime share one handle,
    // so a renewed certificate or CA bundle applies without a restart.
    let (tls_handle, node_pki) = match pki {
        Some(p) => {
            let tls =
                Arc::new(http_server::TlsHandle::new(&p).context("building TLS listener config")?);
            let runtime = Arc::new(cert_renewal::NodePki::new(
                std::path::PathBuf::from(&config.daemon.pki_dir),
                config.daemon.node_id.clone(),
                Arc::clone(&tls),
                p,
            ));
            (Some(tls), Some(runtime))
        }
        None => (None, None),
    };

    // SFTP: bound before the heartbeat reports it. A failure here leaves the
    // node running without SFTP rather than stopping it.
    let (sftp_status, sftp_start) = start_sftp(&config).await;

    // ── 5. Set up the graceful-shutdown broadcast channel ───────────────────
    //
    // The channel capacity of 8 ensures all background tasks receive the
    // signal even if they aren't polling immediately.
    let (shutdown_tx, _) = broadcast::channel::<()>(8);

    // ── 6. Spawn background tasks ────────────────────────────────────────────

    // 6a. Heartbeat task
    let heartbeat_handle = {
        let api = Arc::clone(&api_client);
        let pm = Arc::clone(&process_manager);
        let cfg = Arc::clone(&config);
        let node_pki = node_pki.clone();
        let sftp = Arc::new(sftp_status.clone());
        let rx = shutdown_tx.subscribe();
        tokio::spawn(async move {
            heartbeat::run_heartbeat_loop(api, pm, cfg, node_pki, sftp, rx).await;
        })
    };

    // 6a'. SFTP server
    let sftp_handle = sftp_start.map(|(listener, key)| {
        let api = Arc::clone(&api_client);
        let iso = Arc::clone(&isolation);
        let servers_dir = std::path::PathBuf::from(format!("{}/servers", config.daemon.data_root));
        let rx = shutdown_tx.subscribe();
        tokio::spawn(async move {
            sftp::serve(listener, key, api, iso, servers_dir, rx).await;
        })
    });

    // 6b. Command-poller task
    let poller_handle = {
        let api = Arc::clone(&api_client);
        let pm = Arc::clone(&process_manager);
        let cfg = Arc::clone(&config);
        let rx = shutdown_tx.subscribe();
        tokio::spawn(async move {
            command_poller::run_command_poller(api, pm, cfg, rx).await;
        })
    };

    // 6c. Plugin scanner task (every 5 min)
    let scanner_handle = {
        let api = Arc::clone(&api_client);
        let cfg = Arc::clone(&config);
        let rx = shutdown_tx.subscribe();
        tokio::spawn(async move {
            plugin_scanner::run_plugin_scanner(api, cfg, rx).await;
        })
    };

    // 6d. Network monitor (background 1-second sampling loop)
    let net_mon = net_monitor::NetMonitor::new();
    let net_mon_handle = {
        let mon = net_mon.clone();
        let api = Arc::clone(&api_client);
        tokio::spawn(async move {
            mon.run(Some(api)).await;
        })
    };

    // 6e. Local Axum HTTP server (listener already bound above)
    let http_state = AppState {
        process_manager: Arc::clone(&process_manager),
        node_id: config.daemon.node_id.clone(),
        node_token: config.daemon.node_token.clone(),
        servers_base_dir: format!("{}/servers", config.daemon.data_root),
        backups_base_dir: format!("{}/backups", config.daemon.data_root),
        net_monitor: net_mon,
    };

    let http_legacy_bearer = config.daemon.allow_legacy_bearer;
    let http_require_mtls = config.daemon.require_mtls;
    let http_handle = tokio::spawn(async move {
        let security = http_server::ListenerSecurity {
            tls: tls_handle,
            allow_legacy_bearer: http_legacy_bearer,
            require_mtls: http_require_mtls,
        };
        if let Err(err) =
            http_server::serve_listener(listener, http_server::build_router(http_state), security)
                .await
        {
            // Fatal: otherwise the daemon would keep heartbeating while unreachable.
            error!(%err, "Local HTTP server exited with error; exiting");
            std::process::exit(1);
        }
    });

    // ── 7. Wait for a shutdown signal ────────────────────────────────────────
    wait_for_shutdown_signal().await;
    info!("Shutdown signal received; beginning graceful shutdown");

    // ── 8. Broadcast shutdown to background tasks ────────────────────────────
    //
    // Errors here just mean there are no subscribers, which is fine.
    let _ = shutdown_tx.send(());

    // ── 9. Stop all running server processes ────────────────────────────────
    process_manager.stop_all().await;

    // ── 10. Send a final "offline" heartbeat ────────────────────────────────
    let offline_metrics = HeartbeatMetrics {
        cpu_percent: 0.0,
        ram_used_mb: 0,
        disk_used_mb: 0,
        server_count: 0,
        timestamp: chrono::Utc::now(),
        mtls: node_pki.as_ref().map(|p| p.advert()),
        servers: Vec::new(),
        isolation: Some(isolation.sandbox_status()),
        sftp: Some(sftp_status),
    };
    if let Err(err) = api_client.heartbeat("offline", offline_metrics).await {
        warn!(%err, "Failed to send offline heartbeat (non-fatal)");
    }

    // ── 11. Await background tasks (with a short deadline) ──────────────────
    let _ = tokio::time::timeout(tokio::time::Duration::from_secs(5), async {
        let _ = heartbeat_handle.await;
        let _ = poller_handle.await;
        let _ = scanner_handle.await;
    })
    .await;

    // The HTTP server and network monitor tasks are not cancelable via the
    // broadcast channel, so we abort them directly.
    http_handle.abort();
    net_mon_handle.abort();
    if let Some(h) = sftp_handle {
        h.abort();
    }

    info!("TaleDaemon shut down cleanly");
    Ok(())
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const PKI_MAX_ATTEMPTS: u32 = 5;

/// Ensure the node cert, retrying with backoff (about 1 minute in total).
/// A panel without the CSR endpoint (404/405) is not retried.
async fn bootstrap_pki(config: &Config, api: &ApiClient) -> Result<LoadedPki> {
    let dir = std::path::Path::new(&config.daemon.pki_dir);
    let mut attempt = 1;
    loop {
        match pki::ensure_pki(dir, api, &config.daemon.node_id).await {
            Ok(p) => {
                // Build the TLS config now: a cert the listener cannot use is a
                // bootstrap failure, not something to advertise to the panel.
                http_server::validate_pki(&p).context("node PKI unusable for the TLS listener")?;
                return Ok(p);
            }
            Err(e) if e.downcast_ref::<CsrUnsupported>().is_some() => return Err(e),
            Err(e) if attempt >= PKI_MAX_ATTEMPTS => return Err(e),
            Err(e) => {
                if attempt == 1 {
                    info!("waiting for panel to issue node certificate (up to ~1 min)");
                }
                let delay = std::time::Duration::from_secs(5 * u64::from(attempt));
                warn!(error = %e, attempt, retry_in_s = delay.as_secs(), "mTLS bootstrap attempt failed; retrying");
                tokio::time::sleep(delay).await;
                attempt += 1;
            }
        }
    }
}

/// Minimal tracing subscriber used only while the config is loaded.
fn bootstrap_subscriber() -> impl tracing::Subscriber + Send + Sync {
    let filter = EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info"));
    tracing_subscriber::fmt().with_env_filter(filter).finish()
}

/// Reinitialise tracing with the log level and format specified in the config.
///
/// In production (`env = "production"`) logs are emitted as JSON objects so
/// that they can be ingested by log aggregators (Loki, Datadog, etc.).
/// In development they are emitted in a human-readable pretty format.
fn init_tracing(config: &Config) {
    // Construct the filter from the configured level, falling back to "info".
    let filter = EnvFilter::try_from_default_env()
        .unwrap_or_else(|_| EnvFilter::new(&config.daemon.log_level));

    if config.is_production() {
        let _ = tracing_subscriber::fmt()
            .json()
            .with_env_filter(filter)
            .try_init();
    } else {
        let _ = tracing_subscriber::fmt()
            .pretty()
            .with_env_filter(filter)
            .try_init();
    }
}

/// Build the `NodeRegistration` payload using live host information.
fn build_node_registration(config: &Config) -> NodeRegistration {
    let mut sys = sysinfo::System::new();
    sys.refresh_cpu_usage();
    sys.refresh_memory();

    let cpu_cores = sys.cpus().len().max(
        std::thread::available_parallelism()
            .map(|n| n.get())
            .unwrap_or(1),
    ) as u32;

    let total_ram_mb = heartbeat::bytes_to_mb(sys.total_memory());

    let total_disk_mb = disk_total_mb(&config.daemon.data_root);

    NodeRegistration {
        node_id: config.daemon.node_id.clone(),
        cpu_cores,
        total_ram_mb,
        total_disk_mb,
        version: env!("CARGO_PKG_VERSION").to_string(),
    }
}

/// Returns the total disk space (in MB) on the partition that contains `path`.
fn disk_total_mb(path: &str) -> u64 {
    let target = std::path::Path::new(path);
    let disks = sysinfo::Disks::new_with_refreshed_list();

    // Pick the disk whose mount point is the longest prefix of `path`.
    disks
        .list()
        .iter()
        .filter(|d| target.starts_with(d.mount_point()))
        .max_by_key(|d| d.mount_point().to_string_lossy().len())
        .map(|d| d.total_space() / (1024 * 1024))
        .unwrap_or(0)
}

/// Returns disk space currently in use (in MB) on the partition containing `path`.
pub fn disk_used_mb(path: &str) -> u64 {
    let target = std::path::Path::new(path);
    let disks = sysinfo::Disks::new_with_refreshed_list();

    disks
        .list()
        .iter()
        .filter(|d| target.starts_with(d.mount_point()))
        .max_by_key(|d| d.mount_point().to_string_lossy().len())
        .map(|d| {
            let total = d.total_space() / (1024 * 1024);
            let avail = d.available_space() / (1024 * 1024);
            total.saturating_sub(avail)
        })
        .unwrap_or(0)
}

/// Wait for SIGINT (Ctrl-C) or SIGTERM (on Unix) using Tokio's signal API.
async fn wait_for_shutdown_signal() {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{signal, SignalKind};

        let mut sigint =
            signal(SignalKind::interrupt()).expect("Failed to register SIGINT handler");
        let mut sigterm =
            signal(SignalKind::terminate()).expect("Failed to register SIGTERM handler");

        tokio::select! {
            _ = sigint.recv()  => info!("Received SIGINT"),
            _ = sigterm.recv() => info!("Received SIGTERM"),
        }
    }

    #[cfg(not(unix))]
    {
        // On Windows / other platforms fall back to Ctrl-C only.
        tokio::signal::ctrl_c()
            .await
            .expect("Failed to listen for Ctrl-C");
        info!("Received Ctrl-C");
    }
}

/// Loads the SFTP host key and binds the SFTP port (`sftp_port`, 0 = off).
/// Returns the status the heartbeat reports and, when SFTP runs, what
/// `sftp::serve` needs.
async fn start_sftp(
    config: &Config,
) -> (
    sftp::Status,
    Option<(tokio::net::TcpListener, russh::keys::PrivateKey)>,
) {
    let port = config.daemon.sftp_port;
    if port == 0 {
        info!("SFTP is off (sftp_port = 0)");
        return (sftp::Status::disabled(), None);
    }
    let key = match sftp::load_or_create_host_key(std::path::Path::new(&config.daemon.data_root)) {
        Ok(k) => k,
        Err(e) => {
            error!(error = %format!("{e:#}"), "SFTP disabled: no host key");
            return (sftp::Status::disabled(), None);
        }
    };
    let listener = match sftp::bind(port).await {
        Ok(l) => l,
        Err(e) => {
            error!(error = %format!("{e:#}"), "SFTP disabled: port not available");
            return (sftp::Status::disabled(), None);
        }
    };
    let fingerprint = sftp::fingerprint(&key);
    info!(port, %fingerprint, "SFTP server listening");
    (
        sftp::Status {
            enabled: true,
            port: Some(port),
            host_key_fingerprint: Some(fingerprint),
        },
        Some((listener, key)),
    )
}
