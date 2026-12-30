#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use clap::{CommandFactory, Parser, Subcommand, ValueEnum};
use cordova_node::{auth, backend, config, ws};
use cordova_node_credentials::{
    delete_proxy_password, load_proxy_password, proxy_password_key, store_proxy_password,
};
use cordova_node_model_manager::{parse_catalog_verifying_key, DownloadPolicy, ModelManager};
use cordova_node_proxy::{build_http_client, parse_socks5h_url};
use std::io::{self, IsTerminal, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use url::Url;

const NODE_BEGINNER_GUIDE: &str = r#"=== CORDOVA NODE GUIDE (cordova-node) ===

1. Enroll this node with a Cordova server:
   cordova-node login --server https://cordova.example.invalid --name my-node

2. Run with a local llama.cpp backend:
   cordova-node run --backend llama --llama-bin ./llama-server --llama-model ./model.gguf --model cordova-chat-small-v1

3. Run with an existing loopback llama-server endpoint:
   cordova-node run --backend llama --llama-url http://127.0.0.1:8081 --llama-api-key <key> --model cordova-chat-small-v1

4. Development-only insecure transport (http:// / ws://):
   Pass --dev-insecure-transport explicitly on localhost/LAN dev servers.
"#;

#[derive(Copy, Clone, Debug, PartialEq, Eq, ValueEnum)]
enum BackendMode {
    /// Deterministic local mock backend (no real model weights)
    Mock,
    /// Explicit llama.cpp (llama-server) backend
    Llama,
}

#[derive(Parser)]
#[command(
    name = "cordova-node",
    about = "Cordova community inference node",
    after_help = "Run `cordova-node guide` for quick usage examples or `cordova-node wizard` for interactive setup.",
    after_long_help = NODE_BEGINNER_GUIDE
)]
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

    /// Allow plaintext http:// and ws:// coordinator transport (development only)
    #[arg(
        long,
        env = "CORDOVA_DEV_INSECURE_TRANSPORT",
        global = true,
        default_value_t = false
    )]
    dev_insecure_transport: bool,

    #[command(subcommand)]
    command: Option<Commands>,
}

#[derive(Subcommand)]
enum Commands {
    /// Enroll this node using device-code flow
    Login {
        #[arg(long, default_value = "https://127.0.0.1:8443")]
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
        /// API key for existing loopback llama-server endpoint (required with --llama-url)
        #[arg(long, env = "CORDOVA_LLAMA_API_KEY")]
        llama_api_key: Option<String>,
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
        /// Development only: allow llama.cpp backend to tokenize dev_messages locally when server uses SimpleEstimator (DEV_MODE=1)
        #[arg(
            long,
            env = "CORDOVA_DEV_ALLOW_UNVERIFIED_PROMPT",
            default_value_t = false
        )]
        dev_allow_unverified_prompt: bool,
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
    /// Print operator guide
    Guide,
    /// Explicit interactive setup wizard (requires TTY)
    Wizard,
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
    let proxy_key = proxy_password_key(&raw)
        .unwrap_or_else(|| format!("{}:{}", parsed_cfg.host, parsed_cfg.port));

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

fn escape_xml_attr_or_text(raw: &str) -> String {
    raw.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
        .replace('\'', "&apos;")
}

fn escape_systemd_arg(raw: &str) -> Result<String> {
    if raw.contains('\r') || raw.contains('\n') {
        bail!("service unit path must not contain CR/LF characters");
    }
    Ok(raw
        .replace('%', "%%")
        .replace('\\', "\\\\")
        .replace('"', "\\\""))
}

fn generate_user_service_definition(os: &str, cfg_path: &Path) -> Result<(PathBuf, String)> {
    let home = std::env::var("HOME")
        .or_else(|_| std::env::var("USERPROFILE"))
        .unwrap_or_else(|_| ".".to_string());
    let raw_cfg = cfg_path.display().to_string();
    if raw_cfg.contains('\r') || raw_cfg.contains('\n') {
        bail!("config path must not contain CR/LF characters");
    }
    let exe_path = std::env::current_exe()
        .ok()
        .and_then(|p| std::fs::canonicalize(&p).ok().or(Some(p)))
        .map(|p| p.display().to_string())
        .filter(|s| Path::new(s).is_absolute())
        .unwrap_or_else(|| "/usr/local/bin/cordova-node".to_string());
    if exe_path.contains('\r') || exe_path.contains('\n') {
        bail!("executable path must not contain CR/LF characters");
    }
    let xml_cfg = escape_xml_attr_or_text(&raw_cfg);
    match os {
        "macos" => Ok((
            PathBuf::from(&home).join("Library/LaunchAgents/io.cordova.node.plist"),
            format!(
                "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict><key>Label</key><string>io.cordova.node</string><key>ProgramArguments</key><array><string>{}</string><string>--config</string><string>{}</string><string>run</string><string>--backend</string><string>llama</string></array><key>RunAtLoad</key><true/></dict></plist>\n",
                escape_xml_attr_or_text(&exe_path),
                xml_cfg
            ),
        )),
        "windows" => Ok((
            cfg_path.with_file_name("cordova-node-task.xml"),
            format!(
                "<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\"><Actions><Exec><Command>{}</Command><Arguments>--config &quot;{}&quot; run --backend llama</Arguments></Exec></Actions></Task>\n",
                escape_xml_attr_or_text(&exe_path),
                xml_cfg
            ),
        )),
        _ => Ok((
            PathBuf::from(&home).join(".config/systemd/user/cordova-node.service"),
            format!(
                "[Unit]\nDescription=Cordova Community Inference Node\nAfter=network-online.target\n\n[Service]\nExecStart=\"{}\" --config \"{}\" run --backend llama\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n",
                escape_systemd_arg(&exe_path)?,
                escape_systemd_arg(&raw_cfg)?
            ),
        )),
    }
}

fn canonical_origin(raw: &str) -> Result<String> {
    let u = Url::parse(raw.trim()).context("invalid coordinator origin URL")?;
    let scheme = u.scheme().to_ascii_lowercase();
    if scheme != "https" && scheme != "http" {
        bail!("unsupported coordinator origin scheme: {}", scheme);
    }
    let host = u
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("coordinator origin missing host"))?
        .to_ascii_lowercase();
    let port = u
        .port_or_known_default()
        .ok_or_else(|| anyhow::anyhow!("coordinator origin missing port"))?;
    Ok(format!("{scheme}://{host}:{port}"))
}

fn verify_enrollment_origin(expected_server: &str, returned_origin: &str) -> Result<()> {
    let exp = canonical_origin(expected_server)?;
    let ret = canonical_origin(returned_origin)?;
    if exp != ret {
        bail!(
            "enrollment response server_origin ({ret}) does not match requested --server ({exp})"
        );
    }
    Ok(())
}

fn init_console_utf8() {
    #[cfg(windows)]
    {
        let _ = std::process::Command::new("chcp.com")
            .arg("65001")
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status();
    }
}

fn normalize_server_url(raw: &str) -> String {
    let mut s = raw
        .trim()
        .trim_matches('"')
        .trim_matches('\'')
        .trim()
        .trim_end_matches('/')
        .to_string();
    if s.is_empty() {
        return s;
    }
    let had_scheme = s.starts_with("http://") || s.starts_with("https://");
    if !had_scheme {
        s = format!("https://{}", s);
    }
    if let Ok(mut u) = Url::parse(&s) {
        if !had_scheme && u.port().is_none() {
            let _ = u.set_port(Some(8443));
        }
        return u.to_string().trim_end_matches('/').to_string();
    }
    s
}

fn validate_transport_url(raw: &str, allow_insecure: bool) -> Result<()> {
    let u = Url::parse(raw).map_err(|e| anyhow::anyhow!("invalid server URL: {e}"))?;
    match u.scheme() {
        "https" | "wss" => Ok(()),
        "http" | "ws" if allow_insecure => Ok(()),
        "http" | "ws" => bail!(
            "insecure transport scheme {}:// requires explicit --dev-insecure-transport",
            u.scheme()
        ),
        other => bail!("unsupported server URL scheme: {}", other),
    }
}

fn clean_path_input(raw: &str) -> PathBuf {
    let mut s = raw.trim();
    if ((s.starts_with('"') && s.ends_with('"')) || (s.starts_with('\'') && s.ends_with('\'')))
        && s.len() >= 2
    {
        s = &s[1..s.len() - 1];
    }
    PathBuf::from(s.trim())
}

fn exe_dir_or_cwd() -> PathBuf {
    std::env::current_exe()
        .ok()
        .and_then(|p| p.parent().map(|d| d.to_path_buf()))
        .unwrap_or_else(|| PathBuf::from("."))
}

fn prompt_line(prompt: &str) -> Result<String> {
    print!("{}", prompt);
    let _ = io::stdout().flush();
    let mut line = String::new();
    let n = io::stdin().read_line(&mut line)?;
    if n == 0 {
        bail!("input stream closed (EOF)");
    }
    Ok(line.trim().to_string())
}

fn auto_detect_llama_bin(base_dir: &Path) -> Option<PathBuf> {
    let candidates = [
        base_dir.join("llama-server.exe"),
        PathBuf::from("llama-server.exe"),
        base_dir.join("llama-server"),
    ];
    candidates.into_iter().find(|c| c.is_file())
}

fn find_gguf_in_dir(dir: &Path) -> Option<PathBuf> {
    let entries = std::fs::read_dir(dir).ok()?;
    let mut candidates: Vec<PathBuf> = entries
        .flatten()
        .map(|entry| entry.path())
        .filter(|p| {
            p.is_file()
                && p.file_name()
                    .and_then(|n| n.to_str())
                    .map(|n| n.to_ascii_lowercase().ends_with(".gguf"))
                    .unwrap_or(false)
        })
        .collect();
    candidates.sort_by(|a, b| {
        let a_name = a
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or_default()
            .to_ascii_lowercase();
        let b_name = b
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or_default()
            .to_ascii_lowercase();
        a_name.cmp(&b_name)
    });
    candidates.into_iter().next()
}

fn parse_ollama_list(output: &str) -> Vec<String> {
    let mut models = Vec::new();
    for line in output.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let Some(name) = trimmed.split_whitespace().next() else {
            continue;
        };
        if name.eq_ignore_ascii_case("NAME") {
            continue;
        }
        models.push(name.to_string());
    }
    models
}

fn parse_ollama_modelfile_from(output: &str) -> Option<PathBuf> {
    for line in output.lines() {
        let trimmed = line.trim();
        if let Some(rest) = trimmed
            .strip_prefix("FROM ")
            .or_else(|| trimmed.strip_prefix("from "))
        {
            let candidate = clean_path_input(rest);
            if !candidate.as_os_str().is_empty() {
                return Some(candidate);
            }
        }
    }
    None
}

fn select_ollama_gguf<F>(list_output: &str, mut show_modelfile: F) -> Option<PathBuf>
where
    F: FnMut(&str) -> Option<String>,
{
    for model in parse_ollama_list(list_output) {
        if let Some(modelfile) = show_modelfile(&model) {
            if let Some(candidate) = parse_ollama_modelfile_from(&modelfile) {
                if candidate.is_file() {
                    return Some(candidate);
                }
            }
        }
    }
    None
}

fn auto_detect_gguf(base_dir: &Path) -> Option<PathBuf> {
    if let Some(p) = find_gguf_in_dir(base_dir) {
        return Some(p);
    }
    if let Some(p) = find_gguf_in_dir(Path::new(".")) {
        return Some(p);
    }
    let list_out = match std::process::Command::new("ollama").arg("list").output() {
        Ok(out) if out.status.success() => out,
        Ok(_) => {
            println!("   [i] No local .gguf found and 'ollama list' failed; enter the path to a .gguf model manually.");
            return None;
        }
        Err(_) => {
            println!("   [i] No local .gguf found and Ollama is unavailable; enter the path to a .gguf model manually.");
            return None;
        }
    };
    let list_txt = String::from_utf8_lossy(&list_out.stdout);
    let models = parse_ollama_list(&list_txt);
    if models.is_empty() {
        println!("   [i] No local .gguf found and no Ollama models are installed; enter the path to a .gguf model manually.");
        return None;
    }
    let found = select_ollama_gguf(&list_txt, |model| {
        let out = std::process::Command::new("ollama")
            .args(["show", model, "--modelfile"])
            .output()
            .ok()?;
        if !out.status.success() {
            return None;
        }
        Some(String::from_utf8_lossy(&out.stdout).into_owned())
    });
    if found.is_none() {
        println!("   [i] No local .gguf found and no usable Ollama model file was detected; enter the path to a .gguf model manually.");
    }
    found
}

async fn enroll_node_interactive(
    cfg_path: &Path,
    ca_cert: Option<&Path>,
    proxy_url: Option<&str>,
    allow_insecure_transport: bool,
) -> Result<config::NodeConfig> {
    let server_raw = loop {
        let inp = prompt_line("Coordinator host or URL (e.g. https://127.0.0.1:8443): ")?;
        let norm = normalize_server_url(&inp);
        if !norm.is_empty() && validate_transport_url(&norm, allow_insecure_transport).is_ok() {
            break norm;
        }
        println!("   [!] Enter a valid https:// URL (or http:// with --dev-insecure-transport)");
    };
    let mut name = prompt_line("Node display name [Enter = node-1]: ")?;
    if name.is_empty() {
        name = "node-1".to_string();
    }

    let salt = config::generate_or_load_salt(cfg_path);
    let hwid = config::compute_hwid_hash(&salt);
    let http = build_http_client(ca_cert, proxy_url)?;
    println!("\nConnecting to {} ...", server_raw);
    let enr = auth::start_enrollment(&http, &server_raw, &hwid, &name).await?;

    println!("\n====================================================");
    println!("  USER ENROLLMENT CODE:  {}", enr.user_code);
    println!("====================================================");
    println!(
        "Open {} and approve code: {}",
        enr.verification_uri, enr.user_code
    );
    println!("Waiting for approval (expires at {})...\n", enr.expires_at);

    let tok = auth::poll_enrollment_token_until(
        &http,
        &server_raw,
        &enr.device_code,
        enr.poll_interval_seconds,
        Some(&enr.expires_at),
    )
    .await?;
    verify_enrollment_origin(&server_raw, &tok.server_origin)?;

    let node_cfg = config::NodeConfig {
        server_origin: tok.server_origin,
        node_id: tok.node_id,
        node_secret: tok.node_secret,
        install_salt: salt,
    };
    config::save_config(cfg_path, &node_cfg)?;
    println!(
        "\n[OK] Enrolled node {} and saved credentials to {}\n",
        node_cfg.node_id,
        cfg_path.display()
    );
    Ok(node_cfg)
}

#[allow(clippy::too_many_arguments)]
async fn run_interactive_node_wizard(
    cfg_path: &Path,
    ca_cert: Option<PathBuf>,
    proxy_url: Option<String>,
    catalog_pubkey: Option<String>,
    allowed_model_hosts: String,
    dev_insecure_catalog: bool,
    dev_insecure_transport: bool,
    settings: &config::NodeSettings,
) -> Result<()> {
    let base_dir = exe_dir_or_cwd();
    println!("============================================================");
    println!("  CORDOVA NODE - INTERACTIVE SETUP WIZARD");
    println!("============================================================\n");

    let mut cfg = match config::load_config(cfg_path) {
        Ok(c) => c,
        Err(_) => {
            println!("Node is not enrolled yet. Starting device-code enrollment:\n");
            enroll_node_interactive(
                cfg_path,
                ca_cert.as_deref(),
                proxy_url.as_deref(),
                dev_insecure_transport,
            )
            .await?
        }
    };
    validate_transport_url(&cfg.server_origin, dev_insecure_transport)?;

    let model_dir = settings
        .model_dir
        .clone()
        .unwrap_or_else(config::default_model_dir);
    let max_disk_bytes = settings.max_disk_gib.saturating_mul(1024 * 1024 * 1024);
    let catalog_key = match catalog_pubkey.as_deref() {
        Some(hex_key) if !hex_key.trim().is_empty() => Some(parse_catalog_verifying_key(hex_key)?),
        _ => None,
    };
    let allowed_hosts: Vec<String> = allowed_model_hosts
        .split(',')
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect();
    let dl_policy = DownloadPolicy {
        allowed_hosts,
        allow_loopback_http_for_tests: dev_insecure_catalog,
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

    loop {
        println!("============================================================");
        println!(
            "  Coordinator: {} | Node: {}",
            cfg.server_origin, cfg.node_id
        );
        println!("============================================================");
        println!("  [1] Run with local llama-server + .gguf");
        println!("  [2] Connect to existing loopback llama-server (http://127.0.0.1:8081)");
        println!("  [3] Run mock backend (no model weights)");
        println!("  [4] Re-enroll node");
        println!("  [0] Exit");
        println!("------------------------------------------------------------");

        let choice = prompt_line("Select mode [Enter = 1]: ")?;
        let choice = if choice.is_empty() {
            "1".to_string()
        } else {
            choice
        };

        let opts = ws::ClientOptions {
            ca_cert: ca_cert.clone(),
            proxy_url: proxy_url.clone(),
            allow_insecure_transport: dev_insecure_transport,
            max_concurrency: settings.max_concurrency.max(1),
            ..Default::default()
        };

        match choice.as_str() {
            "0" => return Ok(()),
            "4" => {
                cfg = enroll_node_interactive(
                    cfg_path,
                    ca_cert.as_deref(),
                    proxy_url.as_deref(),
                    dev_insecure_transport,
                )
                .await?;
                continue;
            }
            "1" => {
                let detected_bin = auto_detect_llama_bin(&base_dir);
                let llama_bin = loop {
                    let msg = match &detected_bin {
                        Some(p) => {
                            format!("1) Path to llama-server [Enter = {}]: ", p.display())
                        }
                        None => "1) Path to llama-server executable: ".to_string(),
                    };
                    let raw = prompt_line(&msg)?;
                    let cand = if raw.is_empty() {
                        match &detected_bin {
                            Some(p) => p.clone(),
                            None => {
                                println!("   [!] Path required.");
                                continue;
                            }
                        }
                    } else {
                        clean_path_input(&raw)
                    };
                    if cand.is_file() {
                        break cand;
                    }
                    println!("   [!] File not found: {}", cand.display());
                };

                let detected_gguf = auto_detect_gguf(&base_dir);
                let llama_model = loop {
                    let msg = match &detected_gguf {
                        Some(p) => format!("2) Path to .gguf model [Enter = {}]: ", p.display()),
                        None => "2) Path to .gguf model file: ".to_string(),
                    };
                    let raw = prompt_line(&msg)?;
                    let cand = if raw.is_empty() {
                        match &detected_gguf {
                            Some(p) => p.clone(),
                            None => {
                                println!("   [!] Path to .gguf required.");
                                continue;
                            }
                        }
                    } else {
                        clean_path_input(&raw)
                    };
                    if cand.is_file() {
                        break cand;
                    }
                    println!("   [!] File not found: {}", cand.display());
                };

                let mut model =
                    prompt_line("3) Catalog model ID [Enter = cordova-chat-small-v1]: ")?;
                if model.is_empty() {
                    model = "cordova-chat-small-v1".to_string();
                }

                let llama_cfg = backend::LlamaConfig::from_args(
                    None,
                    Some(llama_bin),
                    Some(llama_model),
                    8081,
                    model,
                    60,
                )?
                .with_max_slots(settings.max_concurrency);

                println!(
                    "\nStarting llama-server for {} (waiting for /health)...",
                    llama_cfg.model_id
                );
                let bk =
                    Arc::new(backend::LlamaServerBackend::start_from_config(&llama_cfg).await?);
                println!(
                    "[OK] llama-server ready at {}; connecting to {} ...\n(Press Ctrl+C to stop)",
                    bk.endpoint, cfg.server_origin
                );
                ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                return Ok(());
            }
            "2" => {
                let mut llama_url =
                    prompt_line("1) Loopback llama-server URL [Enter = http://127.0.0.1:8081]: ")?;
                if llama_url.is_empty() {
                    llama_url = "http://127.0.0.1:8081".to_string();
                }
                let llama_api_key = prompt_line("2) Loopback llama-server API key: ")?;
                if llama_api_key.trim().is_empty() {
                    bail!("--llama-url requires an API key (set CORDOVA_LLAMA_API_KEY or pass it here)");
                }
                let mut model =
                    prompt_line("3) Catalog model ID [Enter = cordova-chat-small-v1]: ")?;
                if model.is_empty() {
                    model = "cordova-chat-small-v1".to_string();
                }
                let llama_cfg =
                    backend::LlamaConfig::from_args(Some(llama_url), None, None, 8081, model, 30)?
                        .with_llama_api_key(Some(llama_api_key))
                        .with_max_slots(settings.max_concurrency);
                let bk =
                    Arc::new(backend::LlamaServerBackend::start_from_config(&llama_cfg).await?);
                println!(
                    "[OK] llama-server ready at {}; connecting to {} ...\n(Press Ctrl+C to stop)",
                    bk.endpoint, cfg.server_origin
                );
                ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                return Ok(());
            }
            "3" => {
                let mut model = prompt_line("Catalog model ID [Enter = cordova-chat-small-v1]: ")?;
                if model.is_empty() {
                    model = "cordova-chat-small-v1".to_string();
                }
                println!(
                    "\n[OK] Starting node {} (mock backend) -> {}\n(Press Ctrl+C to stop)",
                    cfg.node_id, cfg.server_origin
                );
                let bk = Arc::new(backend::MockBackend {
                    model_ids: vec![model],
                    token_delay_ms: 20,
                });
                ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                return Ok(());
            }
            _ => {
                println!("   [!] Invalid selection, choose 0..4.\n");
            }
        }
    }
}

#[tokio::main]
async fn main() -> Result<()> {
    init_console_utf8();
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
    let allow_insecure_transport = cli.dev_insecure_transport;

    let Some(command) = cli.command else {
        let _ = Cli::command().print_help();
        eprintln!();
        bail!("subcommand required (run `cordova-node wizard` for interactive setup)");
    };

    match command {
        Commands::Wizard => {
            if !std::io::stdin().is_terminal() {
                bail!("interactive wizard requires a terminal (TTY)");
            }
            run_interactive_node_wizard(
                &cfg_path,
                ca_cert,
                proxy_url,
                cli.catalog_pubkey,
                cli.allowed_model_hosts,
                cli.dev_insecure_catalog,
                allow_insecure_transport,
                &settings,
            )
            .await?;
        }
        Commands::Login {
            server,
            name,
            install_service,
        } => {
            validate_transport_url(&server, allow_insecure_transport)?;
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
            let tok = auth::poll_enrollment_token_until(
                &http,
                &server,
                &enr.device_code,
                enr.poll_interval_seconds,
                Some(&enr.expires_at),
            )
            .await?;
            verify_enrollment_origin(&server, &tok.server_origin)?;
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
                    generate_user_service_definition(std::env::consts::OS, &cfg_path)?;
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
            llama_api_key,
            llama_bin,
            llama_model,
            llama_port,
            llama_ready_timeout_secs,
            model,
            dev_allow_unverified_prompt,
        } => {
            let cfg = config::load_config(&cfg_path)?;
            validate_transport_url(&cfg.server_origin, allow_insecure_transport)?;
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
                allow_insecure_transport,
                allow_dev_unverified_prompt: dev_allow_unverified_prompt,
                max_concurrency: settings.max_concurrency.max(1),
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
                    )?
                    .with_llama_api_key(llama_api_key)
                    .with_max_slots(settings.max_concurrency)
                    .with_dev_unverified_prompt(dev_allow_unverified_prompt);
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
                if let Some(old_px) = settings.proxy_url.as_deref() {
                    if let Some(key) = proxy_password_key(old_px) {
                        delete_proxy_password(&key, &cfg_path);
                    }
                }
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
                    generate_user_service_definition(std::env::consts::OS, &cfg_path)?;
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
        Commands::Guide => {
            print!("{}", NODE_BEGINNER_GUIDE);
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
                dev_messages: vec![],
                max_tokens: 32,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
                seed: None,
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

    #[test]
    fn test_wizard_url_and_path_helpers() {
        assert_eq!(
            normalize_server_url("192.168.1.10"),
            "https://192.168.1.10:8443"
        );
        assert_eq!(
            normalize_server_url("http://192.168.1.10:9000/"),
            "http://192.168.1.10:9000"
        );
        assert_eq!(
            normalize_server_url(" https://cordova.example/ "),
            "https://cordova.example"
        );
        assert!(validate_transport_url("https://192.168.1.10:8443", false).is_ok());
        assert!(validate_transport_url("http://192.168.1.10:8443", false).is_err());
        assert!(validate_transport_url("http://192.168.1.10:8443", true).is_ok());
        let no_cmd = Cli::try_parse_from(["cordova-node"]).unwrap();
        assert!(no_cmd.command.is_none());
        assert_eq!(
            clean_path_input(r#"  "C:\Models\sample-model.gguf"  "#),
            PathBuf::from(r#"C:\Models\sample-model.gguf"#)
        );
    }

    #[test]
    fn test_find_gguf_in_dir_has_no_model_bias() {
        let dir = std::env::temp_dir().join(format!("cordova-gguf-scan-{}", rand::random::<u64>()));
        std::fs::create_dir_all(&dir).unwrap();
        let alpha = dir.join("alpha-model.gguf");
        let deepseek = dir.join("deepseek-r1.gguf");
        let other = dir.join("README.txt");
        std::fs::write(&deepseek, b"stub").unwrap();
        std::fs::write(&alpha, b"stub").unwrap();
        std::fs::write(&other, b"not a model").unwrap();

        assert_eq!(find_gguf_in_dir(&dir), Some(alpha));
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn test_ollama_list_parsing_and_selection() {
        let output = "\
NAME                    ID              SIZE      MODIFIED
llama3.2:latest         a80c4f17acd5    2.0 GB    2 days ago
qwen2.5:3b              357c53fb659c    1.9 GB    5 days ago

";
        assert_eq!(
            parse_ollama_list(output),
            vec!["llama3.2:latest".to_string(), "qwen2.5:3b".to_string()]
        );
        assert!(parse_ollama_list("NAME ID SIZE MODIFIED\n\n").is_empty());
        assert!(parse_ollama_list("").is_empty());

        let dir =
            std::env::temp_dir().join(format!("cordova-ollama-test-{}", rand::random::<u64>()));
        std::fs::create_dir_all(&dir).unwrap();
        let valid_gguf = dir.join("qwen2.5-3b.gguf");
        std::fs::write(&valid_gguf, b"stub").unwrap();
        let missing_gguf = dir.join("missing.gguf");

        // First model has missing file; selector falls back to second available model.
        let mut queried = Vec::new();
        let selected = select_ollama_gguf(output, |model| {
            queried.push(model.to_string());
            match model {
                "llama3.2:latest" => Some(format!("FROM {}\n", missing_gguf.display())),
                "qwen2.5:3b" => Some(format!("from \"{}\"\n", valid_gguf.display())),
                _ => None,
            }
        });
        assert_eq!(
            queried,
            vec!["llama3.2:latest".to_string(), "qwen2.5:3b".to_string()]
        );
        assert_eq!(selected, Some(valid_gguf));

        // Returns None cleanly when no modelfile resolves to an existing file.
        let none_selected = select_ollama_gguf(output, |_| None);
        assert_eq!(none_selected, None);

        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn test_systemd_unit_escaping_and_enrollment_origin_verification() {
        assert_eq!(escape_systemd_arg("/tmp/a%b\"c").unwrap(), "/tmp/a%%b\\\"c");
        assert!(escape_systemd_arg("/tmp/bad\nline").is_err());
        assert!(escape_systemd_arg("/tmp/bad\rline").is_err());

        let cfg_path = Path::new("/tmp/test%dir/config.json");
        let (_p, body) = generate_user_service_definition("linux", cfg_path).unwrap();
        assert!(body.contains("%%dir"));
        assert!(body.contains("--backend llama"));
        assert!(!body.contains("--backend mock"));
        assert!(!body.contains("ExecStart=cordova-node "));

        assert!(verify_enrollment_origin(
            "https://node.example.com",
            "https://node.example.com:443"
        )
        .is_ok());
        assert!(verify_enrollment_origin(
            "https://node.example.com:8443",
            "https://evil.example.com:8443"
        )
        .is_err());
        assert!(verify_enrollment_origin(
            "https://node.example.com:8443",
            "http://node.example.com:8443"
        )
        .is_err());
    }
}
