#![forbid(unsafe_code)]

use anyhow::{bail, Result};
use clap::{Parser, Subcommand, ValueEnum};
use cordova_node::{auth, backend, config, ws};
use cordova_node_credentials::{load_proxy_password, store_proxy_password};
use cordova_node_model_manager::{parse_catalog_verifying_key, DownloadPolicy, ModelManager};
use cordova_node_proxy::{build_http_client, parse_socks5h_url};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use url::Url;

#[derive(Copy, Clone, Debug, PartialEq, Eq, ValueEnum)]
enum BackendMode {
    /// Deterministic local mock backend (no real model weights)
    Mock,
    /// Explicit llama.cpp (llama-server) backend
    Llama,
}

#[derive(Parser)]
#[command(name = "cordova-node", about = "Cordova community inference node")]
struct Cli {
    #[arg(long, env = "CORDOVA_NODE_CONFIG", global = true)]
    config: Option<PathBuf>,

    /// Path to PEM CA bundle to trust alongside WebPKI roots (also reads CORDOVA_CA_CERT / SSL_CERT_FILE)
    #[arg(long, env = "CORDOVA_CA_CERT", global = true)]
    ca_cert: Option<PathBuf>,

    /// Strict fail-closed proxy URL (only socks5h:// supported)
    #[arg(long, env = "CORDOVA_PROXY", global = true)]
    proxy: Option<String>,

    /// Directory for verified GGUF model cache
    #[arg(long, env = "CORDOVA_MODEL_DIR", global = true)]
    model_dir: Option<PathBuf>,

    /// Maximum model cache budget in GiB (default 20)
    #[arg(long, env = "CORDOVA_MAX_DISK_GIB", global = true)]
    max_disk_gib: Option<u64>,

    /// Maximum calibrated concurrent slots (default 1)
    #[arg(long, env = "CORDOVA_MAX_CONCURRENCY", global = true)]
    max_concurrency: Option<u32>,

    /// Keep running in foreground
    #[arg(long, global = true, default_value_t = false)]
    foreground: bool,

    /// Log verbosity level (error, warn, info, debug)
    #[arg(long, env = "CORDOVA_LOG_LEVEL", global = true)]
    log_level: Option<String>,

    /// Ed25519 hex public key for signed catalog verification
    #[arg(long, env = "CORDOVA_CATALOG_PUBKEY_HEX", global = true)]
    catalog_pubkey: Option<String>,

    /// Comma-separated allowlist of model artifact CDN hostnames
    #[arg(
        long,
        env = "CORDOVA_ALLOWED_MODEL_HOSTS",
        global = true,
        default_value = "models.cordova.invalid"
    )]
    allowed_model_hosts: String,

    /// Allow unsigned catalogs / loopback HTTP downloads (development only)
    #[arg(
        long,
        env = "CORDOVA_DEV_INSECURE_CATALOG",
        global = true,
        default_value_t = false
    )]
    dev_insecure_catalog: bool,

    #[command(subcommand)]
    command: Commands,
}

#[derive(Subcommand)]
enum Commands {
    /// Enroll this node using device-code flow
    Login {
        #[arg(long, default_value = "http://127.0.0.1:8443")]
        server: String,
        #[arg(long, default_value = "my-node")]
        name: String,
        /// Optionally install user-level service unit on completion (systemd --user / launchd / Windows task)
        #[arg(long, default_value_t = false)]
        install_service: bool,
    },
    /// Run the node and connect to the coordinator via WebSocket
    Run {
        #[arg(long, value_enum, default_value_t = BackendMode::Mock)]
        backend: BackendMode,
        /// Existing llama-server HTTP endpoint (mutually exclusive with --llama-bin/--llama-model)
        #[arg(long)]
        llama_url: Option<String>,
        /// Path to local llama-server executable (must be paired with --llama-model)
        #[arg(long)]
        llama_bin: Option<PathBuf>,
        /// Path to local GGUF model file (must be paired with --llama-bin)
        #[arg(long)]
        llama_model: Option<PathBuf>,
        /// Loopback port when spawning a managed local llama-server
        #[arg(long, default_value_t = 8081)]
        llama_port: u16,
        /// Seconds to wait for llama-server /health readiness before failing
        #[arg(long, default_value_t = 15)]
        llama_ready_timeout_secs: u64,
        #[arg(long, default_value = "cordova-chat-small-v1")]
        model: String,
    },
    /// Show enrolled node status and settings without secrets
    Status,
    /// Manage non-secret settings and proxy credentials
    Config {
        #[arg(long)]
        show: bool,
        #[arg(long)]
        clear_proxy: bool,
        #[arg(long, default_value_t = false)]
        install_service: bool,
    },
    /// Remove local node credentials and advise on server revocation
    Logout,
}

fn prepare_proxy_url(
    explicit: Option<&str>,
    settings: &config::NodeSettings,
    cfg_path: &Path,
) -> Result<Option<String>> {
    let from_explicit = explicit.is_some();
    let raw = match explicit.or(settings.proxy_url.as_deref()) {
        Some(s) if !s.trim().is_empty() => s.trim().to_string(),
        _ => return Ok(None),
    };
    let parsed_cfg = parse_socks5h_url(&raw)?;
    let proxy_key = format!("{}:{}", parsed_cfg.host, parsed_cfg.port);

    if let Some(pw) = parsed_cfg.password.as_deref() {
        if from_explicit && pw != "REDACTED" {
            store_proxy_password(&proxy_key, pw, cfg_path)?;
            return Ok(Some(raw));
        }
    }
    if let Some(user) = parsed_cfg.username.as_deref() {
        if let Some(pw) = load_proxy_password(&proxy_key, cfg_path) {
            if let Ok(mut u) = Url::parse(&raw) {
                let _ = u.set_username(user);
                let _ = u.set_password(Some(&pw));
                return Ok(Some(u.to_string()));
            }
        }
    }
    Ok(Some(raw))
}

fn generate_user_service_definition(os: &str, cfg_path: &Path) -> (PathBuf, String) {
    let home = std::env::var("HOME").unwrap_or_else(|_| ".".to_string());
    match os {
        "macos" => (
            PathBuf::from(&home).join("Library/LaunchAgents/io.cordova.node.plist"),
            format!(
                "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict><key>Label</key><string>io.cordova.node</string><key>ProgramArguments</key><array><string>cordova-node</string><string>--config</string><string>{}</string><string>run</string></array><key>RunAtLoad</key><true/></dict></plist>\n",
                cfg_path.display()
            ),
        ),
        "windows" => (
            cfg_path.with_file_name("cordova-node-task.xml"),
            format!(
                "<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\"><Actions><Exec><Command>cordova-node.exe</Command><Arguments>--config \"{}\" run</Arguments></Exec></Actions></Task>\n",
                cfg_path.display()
            ),
        ),
        _ => (
            PathBuf::from(&home).join(".config/systemd/user/cordova-node.service"),
            format!(
                "[Unit]\nDescription=Cordova Community Inference Node\nAfter=network-online.target\n\n[Service]\nExecStart=cordova-node --config {} run\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n",
                cfg_path.display()
            ),
        ),
    }
}

#[tokio::main]
async fn main() -> Result<()> {
    let cli = Cli::parse();
    let cfg_path = cli.config.unwrap_or_else(config::default_config_path);
    let mut settings = config::load_settings(&cfg_path);

    if let Some(md) = cli.model_dir {
        settings.model_dir = Some(md);
    }
    if let Some(gib) = cli.max_disk_gib {
        if gib == 0 {
            bail!("--max-disk-gib must be >= 1");
        }
        settings.max_disk_gib = gib;
    }
    if let Some(mc) = cli.max_concurrency {
        if mc == 0 {
            bail!("--max-concurrency must be >= 1");
        }
        settings.max_concurrency = mc;
    }
    if let Some(lvl) = cli.log_level {
        settings.log_level = lvl;
    }

    let ca_cert = cli.ca_cert;
    let proxy_url = prepare_proxy_url(cli.proxy.as_deref(), &settings, &cfg_path)?;

    match cli.command {
        Commands::Login {
            server,
            name,
            install_service,
        } => {
            if let Some(px) = &proxy_url {
                settings.proxy_url = Some(config::strip_proxy_password(px));
                config::save_settings(&cfg_path, &settings)?;
            }
            let salt = config::generate_or_load_salt(&cfg_path);
            let hwid = config::compute_hwid_hash(&salt);
            let http = build_http_client(ca_cert.as_deref(), proxy_url.as_deref())?;
            let enr = auth::start_enrollment(&http, &server, &hwid, &name).await?;
            println!(
                "Open {} and enter code: {}",
                enr.verification_uri, enr.user_code
            );
            println!("Waiting for approval (expires at {})...", enr.expires_at);
            let tok = auth::poll_enrollment_token(
                &http,
                &server,
                &enr.device_code,
                enr.poll_interval_seconds,
            )
            .await?;
            config::save_config(
                &cfg_path,
                &config::NodeConfig {
                    server_origin: tok.server_origin,
                    node_id: tok.node_id.clone(),
                    node_secret: tok.node_secret,
                    install_salt: salt,
                },
            )?;
            println!(
                "Enrolled node {} (credentials saved safely for {})",
                tok.node_id,
                cfg_path.display()
            );
            if install_service && !cli.foreground {
                let (unit_path, unit_body) =
                    generate_user_service_definition(std::env::consts::OS, &cfg_path);
                if let Some(p) = unit_path.parent() {
                    let _ = std::fs::create_dir_all(p);
                }
                std::fs::write(&unit_path, unit_body)?;
                println!(
                    "Wrote user service unit template to {}",
                    unit_path.display()
                );
            }
        }
        Commands::Run {
            backend,
            llama_url,
            llama_bin,
            llama_model,
            llama_port,
            llama_ready_timeout_secs,
            model,
        } => {
            let cfg = config::load_config(&cfg_path)?;
            let model_dir = settings
                .model_dir
                .clone()
                .unwrap_or_else(config::default_model_dir);
            let max_disk_bytes = settings.max_disk_gib.saturating_mul(1024 * 1024 * 1024);
            let catalog_key = match cli.catalog_pubkey.as_deref() {
                Some(hex_key) if !hex_key.trim().is_empty() => {
                    Some(parse_catalog_verifying_key(hex_key)?)
                }
                _ => None,
            };
            let allowed_hosts: Vec<String> = cli
                .allowed_model_hosts
                .split(',')
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .collect();
            let dl_policy = DownloadPolicy {
                allowed_hosts,
                allow_loopback_http_for_tests: cli.dev_insecure_catalog,
            };
            let model_mgr = Arc::new(ModelManager::new(
                model_dir,
                max_disk_bytes,
                catalog_key,
                dl_policy,
                ca_cert.clone(),
                proxy_url.clone(),
            ));

            let (shut_tx, shut_rx) = tokio::sync::watch::channel(false);
            tokio::spawn(async move {
                let _ = tokio::signal::ctrl_c().await;
                let _ = shut_tx.send(true);
            });

            let opts = ws::ClientOptions {
                ca_cert,
                proxy_url,
                ..Default::default()
            };

            match backend {
                BackendMode::Llama => {
                    let llama_cfg = backend::LlamaConfig::from_args(
                        llama_url,
                        llama_bin,
                        llama_model,
                        llama_port,
                        model,
                        llama_ready_timeout_secs,
                    )?;
                    println!(
                        "Starting llama.cpp backend for model {} (waiting for /health readiness)...",
                        llama_cfg.model_id
                    );
                    let bk =
                        Arc::new(backend::LlamaServerBackend::start_from_config(&llama_cfg).await?);
                    println!(
                        "llama-server ready at {}; connecting node {} -> {}",
                        bk.endpoint, cfg.node_id, cfg.server_origin
                    );
                    ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                }
                BackendMode::Mock => {
                    if llama_url.is_some() || llama_bin.is_some() || llama_model.is_some() {
                        bail!(
                            "llama.cpp options (--llama-url, --llama-bin, --llama-model) cannot be used with --backend mock; pass --backend llama explicitly"
                        );
                    }
                    println!(
                        "Starting cordova-node {} (mock backend) -> {}",
                        cfg.node_id, cfg.server_origin
                    );
                    let bk = Arc::new(backend::MockBackend {
                        model_ids: vec![model],
                        token_delay_ms: 20,
                    });
                    ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                }
            }
        }
        Commands::Status => match config::load_config(&cfg_path) {
            Ok(c) => {
                let px_disp = settings
                    .proxy_url
                    .as_deref()
                    .map(config::redact_proxy_url)
                    .unwrap_or_else(|| "direct".to_string());
                println!(
                    "Enrolled node_id={} server={} proxy={} max_disk_gib={} max_concurrency={}",
                    c.node_id,
                    c.server_origin,
                    px_disp,
                    settings.max_disk_gib,
                    settings.max_concurrency
                );
            }
            Err(e) => println!("Not enrolled ({}): {}", cfg_path.display(), e),
        },
        Commands::Config {
            show,
            clear_proxy,
            install_service,
        } => {
            if clear_proxy {
                settings.proxy_url = None;
            } else if let Some(px) = &proxy_url {
                settings.proxy_url = Some(config::strip_proxy_password(px));
            }
            if !show {
                config::save_settings(&cfg_path, &settings)?;
                println!("Saved configuration to {}", cfg_path.display());
            }
            if install_service {
                let (unit_path, unit_body) =
                    generate_user_service_definition(std::env::consts::OS, &cfg_path);
                if let Some(p) = unit_path.parent() {
                    let _ = std::fs::create_dir_all(p);
                }
                std::fs::write(&unit_path, unit_body)?;
                println!(
                    "Wrote user service unit template to {}",
                    unit_path.display()
                );
            }
            println!(
                "config_path={} model_dir={} max_disk_gib={} max_concurrency={} proxy={} log_level={}",
                cfg_path.display(),
                settings
                    .model_dir
                    .unwrap_or_else(config::default_model_dir)
                    .display(),
                settings.max_disk_gib,
                settings.max_concurrency,
                settings
                    .proxy_url
                    .as_deref()
                    .map(config::redact_proxy_url)
                    .unwrap_or_else(|| "direct".to_string()),
                settings.log_level
            );
        }
        Commands::Logout => {
            config::delete_config(&cfg_path)?;
            println!(
                "Removed local credentials at {}. Also revoke the node in the Cordova dashboard (/dashboard/nodes) to invalidate server tokens immediately.",
                cfg_path.display()
            );
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::InferenceBackend;
    use futures_util::{SinkExt, StreamExt};
    use tokio::net::TcpListener;
    use tokio_tungstenite::tungstenite::Message;

    #[test]
    fn test_config_save_load_permissions() {
        let dir = std::env::temp_dir().join(format!("cordova-node-test-{}", uuid::Uuid::new_v4()));
        let path = dir.join("config.json");
        let cfg = config::NodeConfig {
            server_origin: "http://127.0.0.1:8443".into(),
            node_id: "n-1".into(),
            node_secret: "sec-1".into(),
            install_salt: "salt-1".into(),
        };
        config::save_config_with_keyring(&path, &cfg, false).unwrap();
        let loaded = config::load_config(&path).unwrap();
        assert_eq!(loaded.node_id, "n-1");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600);
        }
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn test_hmac_proof_deterministic() {
        let p1 = auth::compute_proof("secret123", "node-1", "nonce-abc").unwrap();
        let p2 = auth::compute_proof("secret123", "node-1", "nonce-abc").unwrap();
        assert_eq!(p1, p2);
        assert_eq!(p1.len(), 64);
    }

    #[tokio::test]
    async fn test_mock_backend_streams() {
        let bk = backend::MockBackend {
            model_ids: vec!["cordova-chat-small-v1".into()],
            token_delay_ms: 0,
        };
        let (tx, mut rx) = tokio::sync::mpsc::channel(32);
        bk.generate(
            backend::InferenceRequest {
                model_id: "cordova-chat-small-v1".into(),
                input_token_ids: vec![1, 2, 3],
                tokenization_verified: false,
                max_tokens: 32,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
            },
            tx,
        )
        .await
        .unwrap();

        let mut out = String::new();
        let mut chunks = 0usize;
        let mut done = false;
        while let Some(c) = rx.recv().await {
            match c {
                backend::BackendChunk::Delta(t) => {
                    out.push_str(&t);
                    chunks += 1;
                }
                backend::BackendChunk::TokenCount(_) => {}
                backend::BackendChunk::Done { .. } => {
                    done = true;
                    break;
                }
                backend::BackendChunk::Error(e) => panic!("unexpected err: {}", e),
            }
        }
        assert!(done);
        assert_eq!(out, "Hello from Cordova Rust node (cordova-chat-small-v1)!");
        assert_eq!(chunks, out.chars().count().div_ceil(4));
    }

    #[tokio::test]
    async fn test_ws_envelope_roundtrip_with_fake_server() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        let server_task = tokio::spawn(async move {
            let (stream, _) = listener.accept().await.unwrap();
            let mut ws = tokio_tungstenite::accept_async(stream).await.unwrap();
            let hello = ws.next().await.unwrap().unwrap();
            let env: ws::Envelope = serde_json::from_str(hello.to_text().unwrap()).unwrap();
            assert_eq!(env.msg_type, "hello");
            assert_eq!(env.seq, 1);

            let welcome = ws::Envelope {
                v: 1,
                msg_type: "welcome".into(),
                message_id: uuid::Uuid::new_v4().to_string(),
                request_id: None,
                session_id: Some("sess-1".into()),
                seq: 1,
                sent_at: chrono::Utc::now().to_rfc3339(),
                payload: serde_json::json!({"session_id": "sess-1"}),
                error: None,
            };
            ws.send(Message::Text(serde_json::to_string(&welcome).unwrap()))
                .await
                .unwrap();

            let start = ws::Envelope {
                v: 1,
                msg_type: "inference.start".into(),
                message_id: uuid::Uuid::new_v4().to_string(),
                request_id: Some("req-1".into()),
                session_id: Some("sess-1".into()),
                seq: 2,
                sent_at: chrono::Utc::now().to_rfc3339(),
                payload: serde_json::json!({
                    "attempt_id": "att-1",
                    "lease_id": "lease-1",
                    "model_id": "cordova-chat-small-v1",
                    "input_token_ids": [10, 20],
                    "tokenization_verified": false,
                    "max_tokens": 16,
                    "parameters": {"temperature": 0.5, "top_p": 1.0, "stop": []}
                }),
                error: None,
            };
            ws.send(Message::Text(serde_json::to_string(&start).unwrap()))
                .await
                .unwrap();

            let mut got_complete = false;
            while let Some(Ok(Message::Text(txt))) = ws.next().await {
                let msg: ws::Envelope = serde_json::from_str(&txt).unwrap();
                if msg.msg_type == "inference.complete" {
                    got_complete = true;
                    break;
                }
            }
            assert!(got_complete);
        });

        let url = format!("ws://{}/api/node/ws", addr);
        let (ws_stream, _) = tokio_tungstenite::connect_async(url).await.unwrap();
        let (mut sink, mut stream) = ws_stream.split();
        let hello = ws::Envelope {
            v: 1,
            msg_type: "hello".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: None,
            session_id: None,
            seq: 1,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({"node_id": "n1"}),
            error: None,
        };
        sink.send(Message::Text(serde_json::to_string(&hello).unwrap()))
            .await
            .unwrap();
        let _w = stream.next().await.unwrap().unwrap();
        let _s = stream.next().await.unwrap().unwrap();
        let comp = ws::Envelope {
            v: 1,
            msg_type: "inference.complete".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: Some("req-1".into()),
            session_id: Some("sess-1".into()),
            seq: 2,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({"attempt_id": "att-1", "finish_reason": "stop"}),
            error: None,
        };
        sink.send(Message::Text(serde_json::to_string(&comp).unwrap()))
            .await
            .unwrap();
        server_task.await.unwrap();
    }

    #[test]
    fn test_prepare_proxy_url_preserves_password_across_runs() {
        std::env::set_var("CORDOVA_FORCE_FILE_CREDENTIALS", "1");
        let dir =
            std::env::temp_dir().join(format!("cordova-proxy-test-{}", rand::random::<u64>()));
        std::fs::create_dir_all(&dir).unwrap();
        let cfg_path = dir.join("config.json");
        let mut settings = config::NodeSettings::default();

        // 1. Login with explicit proxy URL stores real password and strips password from settings.
        let login_proxy = prepare_proxy_url(
            Some("socks5h://alice:supersecret@127.0.0.1:9050"),
            &settings,
            &cfg_path,
        )
        .unwrap()
        .unwrap();
        assert_eq!(login_proxy, "socks5h://alice:supersecret@127.0.0.1:9050");
        settings.proxy_url = Some(config::strip_proxy_password(&login_proxy));
        config::save_settings(&cfg_path, &settings).unwrap();
        assert!(!settings
            .proxy_url
            .as_deref()
            .unwrap()
            .contains("supersecret"));
        assert!(!settings.proxy_url.as_deref().unwrap().contains("REDACTED"));

        // 2. Subsequent `run` hydrates real password from storage instead of clobbering with REDACTED.
        let reloaded = config::load_settings(&cfg_path);
        let run_proxy = prepare_proxy_url(None, &reloaded, &cfg_path)
            .unwrap()
            .unwrap();
        assert_eq!(run_proxy, "socks5h://alice:supersecret@127.0.0.1:9050");

        // 3. Even if an older config persisted REDACTED password, never overwrite stored password.
        let legacy = config::NodeSettings {
            proxy_url: Some("socks5h://alice:REDACTED@127.0.0.1:9050".into()),
            ..Default::default()
        };
        let legacy_run = prepare_proxy_url(None, &legacy, &cfg_path)
            .unwrap()
            .unwrap();
        assert_eq!(legacy_run, "socks5h://alice:supersecret@127.0.0.1:9050");

        let _ = std::fs::remove_dir_all(dir);
    }
}
