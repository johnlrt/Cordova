#![forbid(unsafe_code)]

use anyhow::{bail, Result};
use clap::{Parser, Subcommand, ValueEnum};
use cordova_node::{auth, backend, config, ws};
use cordova_node_credentials::{load_proxy_password, store_proxy_password};
use cordova_node_model_manager::{parse_catalog_verifying_key, DownloadPolicy, ModelManager};
use cordova_node_proxy::{build_http_client, parse_socks5h_url};
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use url::Url;

const NODE_BEGINNER_GUIDE: &str = r#"=== МИНИ-ГАЙД ДЛЯ ЧАЙНИКОВ: cordova-node.exe (ПК-2: Нода с LLM) ===

ЧТО ЭТО ТАКОЕ:
  Это программа для ПК-2 с нейросетью. Она подключается к серверу (ПК-1) по WebSocket
  и крутит модель deepseek-r1:1.5b через llama-server.exe (или в тестовом mock-режиме).

ВАЖНО ПРО OLLAMA И LLAMA-SERVER.EXE:
  --backend llama работает только по протоколу llama.cpp (llama-server.exe), НЕ через API Ollama!
  1) Скачайте llama-server.exe (+ все .dll из архива) из релизов ggml-org/llama.cpp на GitHub.
  2) Возьмите файл модели .gguf (например с HuggingFace: bartowski/DeepSeek-R1-Distill-Qwen-1.5B-GGUF)
     или вытащите путь к уже скачанному blob-файлу Ollama командой:
       ollama show deepseek-r1:1.5b --modelfile | Select-String "^FROM "

ШАГ 1. Зарегистрируйте ноду на сервере (один раз; подставьте IP ПК-1):
  $env:CORDOVA_FORCE_FILE_CREDENTIALS="1"
  .\cordova-node.exe --config .\node-config.json login --server http://192.168.1.10:8443 --name node-pc2
  (или просто: .\enroll-node.ps1 -ServerUrl http://192.168.1.10:8443)
  Когда появится код вида XXXX-YYYY — подтвердите его на ПК-3 командой:
  .\cordova-user-test.exe --server http://192.168.1.10:8443 --approve-device-code XXXX-YYYY --node-name node-pc2

ШАГ 2. Запустите ноду (выберите один из 3 вариантов):
  А) С реальным llama-server.exe и GGUF (рекомендуется для полной проверки):
     .\cordova-node.exe --config .\node-config.json run --backend llama --llama-bin .\llama-server.exe --llama-model .\DeepSeek-R1-Distill-Qwen-1.5B-Q4_K_M.gguf --model deepseek-r1:1.5b --llama-ready-timeout-secs 60 --dev-allow-unverified-prompt
     (или: .\start-node.ps1 -LlamaBin .\llama-server.exe -LlamaModel .\DeepSeek-R1-Distill-Qwen-1.5B-Q4_K_M.gguf)

  Б) Если llama-server.exe уже запущен у вас отдельно на порту 8081:
     .\cordova-node.exe --config .\node-config.json run --backend llama --llama-url http://127.0.0.1:8081 --model deepseek-r1:1.5b --dev-allow-unverified-prompt

  В) Быстрая проверка сети без весов нейросети (заглушка):
     .\cordova-node.exe --config .\node-config.json run --backend mock --model deepseek-r1:1.5b

ШАГ 3. Что должно появиться в логах при успехе:
  - llama-server ready at http://127.0.0.1:8081...
  - Connected to coordinator (node_id=..., session_id=...)
  - inference.start received: ... model=deepseek-r1:1.5b ...
  - inference.complete: ... finish_reason=stop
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
    after_help = "Подсказка: выполните `cordova-node.exe guide` (или `--help`) для мини-гайда для чайников (ПК-2).",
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

    #[command(subcommand)]
    command: Option<Commands>,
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
    /// Показать мини-гайд для чайников (ПК-2: нода с LLM)
    Guide,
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
    if !s.starts_with("http://") && !s.starts_with("https://") {
        s = format!("http://{}", s);
    }
    if let Ok(mut u) = Url::parse(&s) {
        if u.port().is_none() && u.scheme() == "http" {
            let _ = u.set_port(Some(8443));
        }
        return u.to_string().trim_end_matches('/').to_string();
    }
    s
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
        bail!("входной поток закрыт (EOF)");
    }
    Ok(line.trim().to_string())
}

fn wait_enter_before_close() {
    print!("\nНажмите Enter, чтобы закрыть окно...");
    let _ = io::stdout().flush();
    let mut line = String::new();
    let _ = io::stdin().read_line(&mut line);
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
    let mut fallback: Option<PathBuf> = None;
    for entry in entries.flatten() {
        let p = entry.path();
        if !p.is_file() {
            continue;
        }
        let name = p
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or_default()
            .to_lowercase();
        if name.ends_with(".gguf") {
            if name.contains("deepseek") {
                return Some(p);
            }
            if fallback.is_none() {
                fallback = Some(p);
            }
        }
    }
    fallback
}

fn auto_detect_gguf(base_dir: &Path) -> Option<PathBuf> {
    if let Some(p) = find_gguf_in_dir(base_dir) {
        return Some(p);
    }
    if let Some(p) = find_gguf_in_dir(Path::new(".")) {
        return Some(p);
    }
    if let Ok(out) = std::process::Command::new("ollama")
        .args(["show", "deepseek-r1:1.5b", "--modelfile"])
        .output()
    {
        if out.status.success() {
            let txt = String::from_utf8_lossy(&out.stdout);
            for line in txt.lines() {
                let trimmed = line.trim();
                if let Some(rest) = trimmed
                    .strip_prefix("FROM ")
                    .or_else(|| trimmed.strip_prefix("from "))
                {
                    let candidate = clean_path_input(rest);
                    if candidate.is_file() {
                        return Some(candidate);
                    }
                }
            }
        }
    }
    None
}

async fn enroll_node_interactive(
    cfg_path: &Path,
    ca_cert: Option<&Path>,
    proxy_url: Option<&str>,
) -> Result<config::NodeConfig> {
    let server_raw = loop {
        let inp = prompt_line("Введите IP или адрес сервера ПК-1 (например 192.168.1.10): ")?;
        let norm = normalize_server_url(&inp);
        if !norm.is_empty() && Url::parse(&norm).is_ok() {
            break norm;
        }
        println!("   [!] Введите корректный IP или URL, например 192.168.1.10");
    };
    let mut name = prompt_line("Имя этого компьютера / ноды [Enter = node-pc2]: ")?;
    if name.is_empty() {
        name = "node-pc2".to_string();
    }

    let salt = config::generate_or_load_salt(cfg_path);
    let hwid = config::compute_hwid_hash(&salt);
    let http = build_http_client(ca_cert, proxy_url)?;
    println!("\nПодключаюсь к {} ...", server_raw);
    let enr = auth::start_enrollment(&http, &server_raw, &hwid, &name).await?;

    println!("\n====================================================");
    println!("  КОД ПОДКЛЮЧЕНИЯ НОДЫ:  {}", enr.user_code);
    println!("====================================================");
    println!("Откройте на ПК-3 программу cordova-user-test.exe,");
    println!("выберите пункт [1] и введите этот код: {}", enr.user_code);
    println!("Жду подтверждения с ПК-3 (до {})...\n", enr.expires_at);

    let tok = auth::poll_enrollment_token(
        &http,
        &server_raw,
        &enr.device_code,
        enr.poll_interval_seconds,
    )
    .await?;

    let node_cfg = config::NodeConfig {
        server_origin: tok.server_origin,
        node_id: tok.node_id,
        node_secret: tok.node_secret,
        install_salt: salt,
    };
    config::save_config(cfg_path, &node_cfg)?;
    println!(
        "\n[OK] Нода {} успешно привязана и сохранена в {}\n",
        node_cfg.node_id,
        cfg_path.display()
    );
    Ok(node_cfg)
}

async fn run_interactive_node_wizard(
    cfg_path: &Path,
    ca_cert: Option<PathBuf>,
    proxy_url: Option<String>,
    catalog_pubkey: Option<String>,
    allowed_model_hosts: String,
    dev_insecure_catalog: bool,
    settings: &config::NodeSettings,
) -> Result<()> {
    std::env::set_var("CORDOVA_FORCE_FILE_CREDENTIALS", "1");

    let base_dir = exe_dir_or_cwd();
    println!("============================================================");
    println!("  CORDOVA — ПК-2 (НОДА С НЕЙРОСЕТЬЮ) — ПРОСТОЙ ЗАПУСК");
    println!("============================================================\n");

    let mut cfg = match config::load_config(cfg_path) {
        Ok(c) => c,
        Err(_) => {
            println!("Нода ещё не привязана к серверу ПК-1. Начнём быструю привязку:\n");
            enroll_node_interactive(cfg_path, ca_cert.as_deref(), proxy_url.as_deref()).await?
        }
    };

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

    loop {
        println!("============================================================");
        println!(
            "  Сервер ПК-1: {} | Нода: {}",
            cfg.server_origin, cfg.node_id
        );
        println!("============================================================");
        println!("  [1] Запустить с реальной нейросетью (llama-server.exe + .gguf)");
        println!("  [2] Подключиться к уже запущенному llama-server (http://127.0.0.1:8081)");
        println!("  [3] Быстрый тест сети БЕЗ нейросети (режим заглушки / Mock)");
        println!("  [4] Перепривязать ноду к другому серверу ПК-1");
        println!("  [0] Выход");
        println!("------------------------------------------------------------");

        let choice = prompt_line("Выберите режим [Enter = 1]: ")?;
        let choice = if choice.is_empty() {
            "1".to_string()
        } else {
            choice
        };

        let (shut_tx, shut_rx) = tokio::sync::watch::channel(false);
        tokio::spawn(async move {
            let _ = tokio::signal::ctrl_c().await;
            let _ = shut_tx.send(true);
        });
        let opts = ws::ClientOptions {
            ca_cert: ca_cert.clone(),
            proxy_url: proxy_url.clone(),
            ..Default::default()
        };

        match choice.as_str() {
            "0" => return Ok(()),
            "4" => {
                cfg = enroll_node_interactive(cfg_path, ca_cert.as_deref(), proxy_url.as_deref())
                    .await?;
                continue;
            }
            "1" => {
                let detected_bin = auto_detect_llama_bin(&base_dir);
                let llama_bin = loop {
                    let msg = match &detected_bin {
                        Some(p) => {
                            format!("1) Путь к llama-server.exe [Enter = {}]: ", p.display())
                        }
                        None => {
                            "1) Перетащите сюда llama-server.exe (или введите путь): ".to_string()
                        }
                    };
                    let raw = prompt_line(&msg)?;
                    let cand = if raw.is_empty() {
                        match &detected_bin {
                            Some(p) => p.clone(),
                            None => {
                                println!("   [!] Путь не указан. Скачайте llama-server.exe из релизов llama.cpp.");
                                continue;
                            }
                        }
                    } else {
                        clean_path_input(&raw)
                    };
                    if cand.is_file() {
                        break cand;
                    }
                    println!("   [!] Файл не найден: {}", cand.display());
                };

                let detected_gguf = auto_detect_gguf(&base_dir);
                let llama_model = loop {
                    let msg = match &detected_gguf {
                        Some(p) => format!(
                            "2) Путь к файлу модели .gguf [Enter = {}]: ",
                            p.display()
                        ),
                        None => "2) Перетащите сюда файл .gguf (например DeepSeek-R1-Distill-Qwen-1.5B-Q4_K_M.gguf): ".to_string(),
                    };
                    let raw = prompt_line(&msg)?;
                    let cand = if raw.is_empty() {
                        match &detected_gguf {
                            Some(p) => p.clone(),
                            None => {
                                println!("   [!] Путь к .gguf не указан.");
                                continue;
                            }
                        }
                    } else {
                        clean_path_input(&raw)
                    };
                    if cand.is_file() {
                        break cand;
                    }
                    println!("   [!] Файл не найден: {}", cand.display());
                };

                let mut model = prompt_line("3) Имя модели в сети [Enter = deepseek-r1:1.5b]: ")?;
                if model.is_empty() {
                    model = "deepseek-r1:1.5b".to_string();
                }

                let llama_cfg = backend::LlamaConfig::from_args(
                    None,
                    Some(llama_bin),
                    Some(llama_model),
                    8081,
                    model,
                    60,
                )?
                .with_dev_unverified_prompt(true);

                println!(
                    "\nЗапускаю llama-server.exe для модели {} (жду готовности /health)...",
                    llama_cfg.model_id
                );
                let bk =
                    Arc::new(backend::LlamaServerBackend::start_from_config(&llama_cfg).await?);
                println!(
                    "[OK] llama-server готов на {}; подключаюсь к {} ...\n(Не закрывайте окно. Для остановки нажмите Ctrl+C)",
                    bk.endpoint, cfg.server_origin
                );
                ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                return Ok(());
            }
            "2" => {
                let mut llama_url = prompt_line(
                    "1) Адрес уже запущенного llama-server [Enter = http://127.0.0.1:8081]: ",
                )?;
                if llama_url.is_empty() {
                    llama_url = "http://127.0.0.1:8081".to_string();
                }
                let mut model = prompt_line("2) Имя модели в сети [Enter = deepseek-r1:1.5b]: ")?;
                if model.is_empty() {
                    model = "deepseek-r1:1.5b".to_string();
                }
                let llama_cfg =
                    backend::LlamaConfig::from_args(Some(llama_url), None, None, 8081, model, 30)?
                        .with_dev_unverified_prompt(true);
                let bk =
                    Arc::new(backend::LlamaServerBackend::start_from_config(&llama_cfg).await?);
                println!(
                    "[OK] llama-server готов на {}; подключаюсь к {} ...\n(Не закрывайте окно. Для остановки нажмите Ctrl+C)",
                    bk.endpoint, cfg.server_origin
                );
                ws::run_node_loop_with_options(cfg, bk, Some(model_mgr), opts, shut_rx).await?;
                return Ok(());
            }
            "3" => {
                let mut model = prompt_line("Имя модели для теста [Enter = deepseek-r1:1.5b]: ")?;
                if model.is_empty() {
                    model = "deepseek-r1:1.5b".to_string();
                }
                println!(
                    "\n[OK] Запускаю ноду {} в тестовом MOCK-режиме -> {}\n(Не закрывайте окно. Для остановки нажмите Ctrl+C)",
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
                println!("   [!] Неверный выбор, введите цифру от 0 до 4.\n");
            }
        }
    }
}

#[tokio::main]
async fn main() -> Result<()> {
    init_console_utf8();
    let cli = Cli::parse();
    let interactive = cli.command.is_none();
    let cfg_path = cli.config.unwrap_or_else(|| {
        if interactive {
            exe_dir_or_cwd().join("node-config.json")
        } else {
            config::default_config_path()
        }
    });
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

    let Some(command) = cli.command else {
        if let Err(e) = run_interactive_node_wizard(
            &cfg_path,
            ca_cert,
            proxy_url,
            cli.catalog_pubkey,
            cli.allowed_model_hosts,
            cli.dev_insecure_catalog,
            &settings,
        )
        .await
        {
            let msg = format!("{e:#}");
            eprintln!("\n[ОШИБКА] {msg}");
            if !msg.contains("EOF") {
                wait_enter_before_close();
            }
            std::process::exit(1);
        }
        return Ok(());
    };

    match command {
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
            dev_allow_unverified_prompt,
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
                    )?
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
            "http://192.168.1.10:8443"
        );
        assert_eq!(
            normalize_server_url("http://192.168.1.10:9000/"),
            "http://192.168.1.10:9000"
        );
        assert_eq!(
            normalize_server_url(" https://cordova.example/ "),
            "https://cordova.example"
        );
        assert_eq!(
            clean_path_input(r#"  "C:\Models\deepseek-r1.gguf"  "#),
            PathBuf::from(r#"C:\Models\deepseek-r1.gguf"#)
        );
    }
}
