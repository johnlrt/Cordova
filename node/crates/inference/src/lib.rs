#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use chrono::Utc;
use cordova_contracts::{NodeModel, NodeModelState};
use futures_util::StreamExt;
use rand::RngCore;
use reqwest::{redirect::Policy, Client, StatusCode, Url};
use serde::{Deserialize, Serialize};
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex as StdMutex};
use std::time::{Duration, Instant};
use tokio::process::{Child, Command};
use tokio::sync::{mpsc, Mutex, OwnedSemaphorePermit, Semaphore};
use url::Host;

pub type NodeModelInfo = NodeModel;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ChatMessage {
    pub role: String,
    pub content: String,
}

#[derive(Debug, Clone)]
pub struct InferenceRequest {
    pub model_id: String,
    pub input_token_ids: Vec<i64>,
    pub tokenization_verified: bool,
    pub dev_messages: Vec<ChatMessage>,
    pub max_tokens: u32,
    pub temperature: f64,
    pub top_p: f64,
    pub stop: Vec<String>,
    pub seed: Option<i64>,
}

#[derive(Debug, Clone)]
pub enum BackendChunk {
    Delta(String),
    TokenCount(u32),
    Done { finish_reason: String },
    Error(String),
}

pub trait InferenceBackend: Send + Sync {
    fn models(&self) -> Vec<NodeModelInfo>;
    fn generate(
        &self,
        req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
    ) -> impl std::future::Future<Output = Result<()>> + Send;
    fn generate_cancellable(
        &self,
        req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
        _cancel_rx: tokio::sync::watch::Receiver<bool>,
    ) -> impl std::future::Future<Output = Result<()>> + Send {
        self.generate(req, tx)
    }
    fn shutdown(&self) -> impl std::future::Future<Output = ()> + Send {
        async {}
    }
    fn is_quarantined(&self) -> bool {
        false
    }
}

pub struct MockBackend {
    pub model_ids: Vec<String>,
    pub token_delay_ms: u64,
}

impl Default for MockBackend {
    fn default() -> Self {
        Self {
            model_ids: vec!["cordova-chat-small-v1".to_string()],
            token_delay_ms: 25,
        }
    }
}

impl InferenceBackend for MockBackend {
    fn models(&self) -> Vec<NodeModelInfo> {
        let now = Utc::now().to_rfc3339();
        self.model_ids
            .iter()
            .map(|id| NodeModelInfo {
                model_id: id.clone(),
                state: NodeModelState::Loaded,
                active_slots: 0,
                max_slots: 4,
                verified_capacity_bytes: 0,
                updated_at: now.clone(),
            })
            .collect()
    }

    async fn generate(&self, req: InferenceRequest, tx: mpsc::Sender<BackendChunk>) -> Result<()> {
        let full = format!("Hello from Cordova Rust node ({})!", req.model_id);
        let chars: Vec<char> = full.chars().collect();
        for chunk in chars.chunks(4) {
            let delta: String = chunk.iter().collect();
            if tx.send(BackendChunk::Delta(delta)).await.is_err() {
                return Ok(());
            }
            if self.token_delay_ms > 0 {
                tokio::time::sleep(Duration::from_millis(self.token_delay_ms)).await;
            }
        }
        let _ = tx
            .send(BackendChunk::Done {
                finish_reason: "stop".to_string(),
            })
            .await;
        Ok(())
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum LlamaMode {
    Endpoint {
        url: String,
    },
    Managed {
        bin_path: PathBuf,
        model_path: PathBuf,
        port: u16,
    },
}

#[derive(Clone, PartialEq, Eq)]
pub struct LlamaConfig {
    pub mode: LlamaMode,
    pub model_id: String,
    pub ready_timeout: Duration,
    pub allow_unverified_prompt: bool,
    pub api_key: Option<String>,
    pub max_slots: u32,
}

impl std::fmt::Debug for LlamaConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LlamaConfig")
            .field("mode", &self.mode)
            .field("model_id", &self.model_id)
            .field("ready_timeout", &self.ready_timeout)
            .field("allow_unverified_prompt", &self.allow_unverified_prompt)
            .field("api_key", &self.api_key.as_ref().map(|_| "[REDACTED]"))
            .field("max_slots", &self.max_slots)
            .finish()
    }
}

impl LlamaConfig {
    pub fn from_args(
        llama_url: Option<String>,
        llama_bin: Option<PathBuf>,
        llama_model: Option<PathBuf>,
        llama_port: u16,
        model_id: String,
        ready_timeout_secs: u64,
    ) -> Result<Self> {
        let model_id = model_id.trim().to_string();
        if model_id.is_empty() {
            bail!("--model must not be empty when running with --backend llama");
        }
        if ready_timeout_secs == 0 {
            bail!("--llama-ready-timeout-secs must be greater than 0");
        }

        let has_url = llama_url
            .as_deref()
            .map(|s| !s.trim().is_empty())
            .unwrap_or(false);
        let has_bin = llama_bin.is_some();
        let has_model = llama_model.is_some();

        if has_url && (has_bin || has_model) {
            bail!(
                "ambiguous llama.cpp configuration: specify either --llama-url OR (--llama-bin and --llama-model), not both"
            );
        }

        let mode = if has_url {
            let raw = llama_url.unwrap_or_default();
            let validated = validate_llama_url(&raw)?;
            LlamaMode::Endpoint { url: validated }
        } else if has_bin || has_model {
            let bin_path = llama_bin.ok_or_else(|| {
                anyhow::anyhow!(
                    "--llama-model requires --llama-bin <PATH_TO_LLAMA_SERVER> (or use --llama-url for an already-running llama-server)"
                )
            })?;
            let model_path = llama_model.ok_or_else(|| {
                anyhow::anyhow!(
                    "--llama-bin requires --llama-model <PATH_TO_MODEL.gguf> (or use --llama-url for an already-running llama-server)"
                )
            })?;
            if llama_port == 0 {
                bail!("--llama-port must be between 1 and 65535");
            }
            validate_runner_binary(&bin_path)?;
            validate_model_file(&model_path)?;
            LlamaMode::Managed {
                bin_path,
                model_path,
                port: llama_port,
            }
        } else {
            bail!(
                "--backend llama requires either --llama-url <URL> (e.g. http://127.0.0.1:8081) or both --llama-bin <PATH> and --llama-model <PATH>"
            );
        };

        Ok(Self {
            mode,
            model_id,
            ready_timeout: Duration::from_secs(ready_timeout_secs),
            allow_unverified_prompt: false,
            api_key: None,
            max_slots: LLAMA_MAX_SLOTS,
        })
    }

    pub fn with_dev_unverified_prompt(mut self, allow: bool) -> Self {
        self.allow_unverified_prompt = allow;
        self
    }

    pub fn with_llama_api_key(mut self, api_key: Option<String>) -> Self {
        self.api_key = api_key
            .map(|k| k.trim().to_string())
            .filter(|k| !k.is_empty());
        self
    }

    pub fn with_max_slots(mut self, max_slots: u32) -> Self {
        self.max_slots = max_slots.max(1);
        self
    }
}

pub fn validate_llama_url(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    let parsed = Url::parse(trimmed).with_context(|| {
        format!(
            "invalid --llama-url {:?}: expected http:// or https:// loopback URL (for example http://127.0.0.1:8081)",
            raw
        )
    })?;
    match parsed.scheme() {
        "http" | "https" => {}
        other => bail!(
            "invalid --llama-url {:?}: unsupported scheme {:?} (only http and https are allowed)",
            raw,
            other
        ),
    }
    if !parsed.username().is_empty() || parsed.password().is_some() {
        bail!("invalid --llama-url: embedded credentials are forbidden");
    }
    if parsed.query().is_some() || parsed.fragment().is_some() {
        bail!("invalid --llama-url: query and fragment components are forbidden");
    }
    let is_loopback = match parsed.host() {
        Some(Host::Domain(h)) => h.eq_ignore_ascii_case("localhost"),
        Some(Host::Ipv4(v4)) => v4.is_loopback(),
        Some(Host::Ipv6(v6)) => {
            v6.is_loopback() || v6.to_ipv4_mapped().is_some_and(|v4| v4.is_loopback())
        }
        None => false,
    };
    if !is_loopback {
        bail!(
            "invalid --llama-url: only loopback addresses (localhost, 127.0.0.1, ::1) are allowed"
        );
    }
    Ok(trimmed.trim_end_matches('/').to_string())
}

fn validate_runner_binary(path: &Path) -> Result<()> {
    let meta = std::fs::metadata(path).with_context(|| {
        format!(
            "llama.cpp runner binary not found at {} (pass a valid --llama-bin path)",
            path.display()
        )
    })?;
    if !meta.is_file() {
        bail!("--llama-bin path {} is not a regular file", path.display());
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if meta.permissions().mode() & 0o111 == 0 {
            bail!(
                "--llama-bin path {} is not executable (chmod +x required)",
                path.display()
            );
        }
    }
    Ok(())
}

fn validate_model_file(path: &Path) -> Result<()> {
    let meta = std::fs::metadata(path).with_context(|| {
        format!(
            "model file not found at {} (pass a valid --llama-model GGUF path)",
            path.display()
        )
    })?;
    if !meta.is_file() {
        bail!(
            "--llama-model path {} is not a regular file",
            path.display()
        );
    }
    if meta.len() == 0 {
        bail!("--llama-model file {} is empty", path.display());
    }
    Ok(())
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum HealthState {
    Ready,
    Loading(String),
    Unhealthy(StatusCode, String),
    Unreachable(String),
}

const LLAMA_MAX_SLOTS: u32 = 2;
const MAX_SSE_BUFFER_BYTES: usize = 256 * 1024;
const MAX_JSON_RESPONSE_BYTES: usize = 4 * 1024 * 1024;

struct SlotGuard {
    _permit: OwnedSemaphorePermit,
    slot_id: u32,
    free_slots: Arc<StdMutex<Vec<u32>>>,
    quarantined: Arc<AtomicBool>,
    cleaned: bool,
    active_slots: Arc<AtomicU32>,
}

impl Drop for SlotGuard {
    fn drop(&mut self) {
        let mut cur = self.active_slots.load(Ordering::SeqCst);
        while cur > 0 {
            match self.active_slots.compare_exchange_weak(
                cur,
                cur - 1,
                Ordering::SeqCst,
                Ordering::SeqCst,
            ) {
                Ok(_) => break,
                Err(next) => cur = next,
            }
        }
        if self.cleaned {
            if let Ok(mut g) = self.free_slots.lock() {
                g.push(self.slot_id);
            }
        } else {
            // Never return an uncleaned KV slot to the pool; quarantine backend pending respawn/reload.
            self.quarantined.store(true, Ordering::SeqCst);
        }
    }
}

pub struct LlamaServerBackend {
    pub endpoint: String,
    pub model_id: String,
    client: Client,
    api_secret: Mutex<Option<String>>,
    managed_spec: Option<(PathBuf, PathBuf, u16, Duration)>,
    slot_save_dir: Option<PathBuf>,
    child: Mutex<Option<Child>>,
    respawn_lock: Mutex<()>,
    child_generation: Arc<AtomicU64>,
    require_slot_erase: bool,
    allow_unverified_prompt: bool,
    quarantined: Arc<AtomicBool>,
    max_slots: u32,
    active_slots: Arc<AtomicU32>,
    slot_sem: Arc<Semaphore>,
    free_slots: Arc<StdMutex<Vec<u32>>>,
}

impl Drop for LlamaServerBackend {
    fn drop(&mut self) {
        if let Some(dir) = self.slot_save_dir.take() {
            let _ = std::fs::remove_dir_all(dir);
        }
    }
}

fn create_slot_save_dir() -> Result<PathBuf> {
    let dir = std::env::temp_dir().join(format!("cordova-llama-slots-{}", generate_api_secret()));
    std::fs::create_dir(&dir)
        .with_context(|| format!("create llama slot-save-path dir {}", dir.display()))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&dir, std::fs::Permissions::from_mode(0o700))
            .with_context(|| format!("chmod 0700 {}", dir.display()))?;
    }
    Ok(dir)
}

fn generate_api_secret() -> String {
    let mut key_bytes = [0u8; 32];
    rand::thread_rng().fill_bytes(&mut key_bytes);
    hex::encode(key_bytes)
}

fn build_loopback_client() -> Result<Client> {
    Client::builder()
        .no_proxy()
        .redirect(Policy::none())
        .build()
        .context("build loopback HTTP client")
}

impl LlamaServerBackend {
    fn init_slot_pool(max_slots: u32) -> (Arc<Semaphore>, Arc<StdMutex<Vec<u32>>>) {
        let slots: Vec<u32> = (0..max_slots).rev().collect();
        (
            Arc::new(Semaphore::new(max_slots as usize)),
            Arc::new(StdMutex::new(slots)),
        )
    }

    /// Test-only helper that connects to an unauthenticated local HTTP imitator with
    /// `require_slot_erase = false`. Production callers MUST use
    /// [`LlamaServerBackend::start_from_config`] or [`LlamaServerBackend::connect_existing_strict`].
    #[cfg(any(test, feature = "test-helpers"))]
    pub fn connect_existing(endpoint: String, model_id: String) -> Self {
        let (slot_sem, free_slots) = Self::init_slot_pool(LLAMA_MAX_SLOTS);
        Self {
            endpoint: endpoint.trim_end_matches('/').to_string(),
            model_id,
            client: build_loopback_client().expect("build loopback HTTP client"),
            api_secret: Mutex::new(None),
            managed_spec: None,
            slot_save_dir: None,
            child: Mutex::new(None),
            respawn_lock: Mutex::new(()),
            child_generation: Arc::new(AtomicU64::new(0)),
            require_slot_erase: false,
            allow_unverified_prompt: false,
            quarantined: Arc::new(AtomicBool::new(false)),
            max_slots: LLAMA_MAX_SLOTS,
            active_slots: Arc::new(AtomicU32::new(0)),
            slot_sem,
            free_slots,
        }
    }

    pub fn connect_existing_strict(endpoint: String, model_id: String, api_secret: String) -> Self {
        Self::connect_existing_strict_with_slots(endpoint, model_id, api_secret, LLAMA_MAX_SLOTS)
    }

    pub fn connect_existing_strict_with_slots(
        endpoint: String,
        model_id: String,
        api_secret: String,
        max_slots: u32,
    ) -> Self {
        let max_slots = max_slots.max(1);
        let (slot_sem, free_slots) = Self::init_slot_pool(max_slots);
        Self {
            endpoint: endpoint.trim_end_matches('/').to_string(),
            model_id,
            client: build_loopback_client().expect("build loopback HTTP client"),
            api_secret: Mutex::new(Some(api_secret)),
            managed_spec: None,
            slot_save_dir: None,
            child: Mutex::new(None),
            respawn_lock: Mutex::new(()),
            child_generation: Arc::new(AtomicU64::new(0)),
            require_slot_erase: true,
            allow_unverified_prompt: false,
            quarantined: Arc::new(AtomicBool::new(false)),
            max_slots,
            active_slots: Arc::new(AtomicU32::new(0)),
            slot_sem,
            free_slots,
        }
    }

    pub async fn start_from_config(cfg: &LlamaConfig) -> Result<Self> {
        let max_slots = cfg.max_slots.max(1);
        match &cfg.mode {
            LlamaMode::Endpoint { url } => {
                let validated_url = validate_llama_url(url)?;
                let api_key = cfg
                    .api_key
                    .as_deref()
                    .map(str::trim)
                    .filter(|k| !k.is_empty())
                    .ok_or_else(|| {
                        anyhow::anyhow!(
                            "--llama-url requires --llama-api-key (or CORDOVA_LLAMA_API_KEY) for authenticated loopback llama-server access and slot erasure"
                        )
                    })?
                    .to_string();
                let mut bk = Self::connect_existing_strict_with_slots(
                    validated_url,
                    cfg.model_id.clone(),
                    api_key,
                    max_slots,
                );
                bk.allow_unverified_prompt = cfg.allow_unverified_prompt;
                bk.wait_until_ready(cfg.ready_timeout, false).await?;
                Ok(bk)
            }
            LlamaMode::Managed {
                bin_path,
                model_path,
                port,
            } => {
                let api_secret = generate_api_secret();

                let actual_port = if *port == 0 {
                    let ln = std::net::TcpListener::bind("127.0.0.1:0")?;
                    let p = ln.local_addr()?.port();
                    drop(ln);
                    p
                } else {
                    *port
                };

                let slot_save_dir = create_slot_save_dir()?;
                let child = match Self::spawn_process(
                    bin_path,
                    model_path,
                    actual_port,
                    &api_secret,
                    max_slots,
                    &slot_save_dir,
                ) {
                    Ok(c) => c,
                    Err(e) => {
                        let _ = std::fs::remove_dir_all(&slot_save_dir);
                        return Err(e);
                    }
                };
                let (slot_sem, free_slots) = Self::init_slot_pool(max_slots);
                let bk = Self {
                    endpoint: format!("http://127.0.0.1:{}", actual_port),
                    model_id: cfg.model_id.clone(),
                    client: build_loopback_client()?,
                    api_secret: Mutex::new(Some(api_secret)),
                    managed_spec: Some((
                        bin_path.clone(),
                        model_path.clone(),
                        actual_port,
                        cfg.ready_timeout,
                    )),
                    slot_save_dir: Some(slot_save_dir),
                    child: Mutex::new(Some(child)),
                    respawn_lock: Mutex::new(()),
                    child_generation: Arc::new(AtomicU64::new(1)),
                    require_slot_erase: true,
                    allow_unverified_prompt: cfg.allow_unverified_prompt,
                    quarantined: Arc::new(AtomicBool::new(false)),
                    max_slots,
                    active_slots: Arc::new(AtomicU32::new(0)),
                    slot_sem,
                    free_slots,
                };
                bk.wait_until_ready(cfg.ready_timeout, true).await?;
                Ok(bk)
            }
        }
    }

    fn spawn_process(
        bin_path: &Path,
        model_path: &Path,
        port: u16,
        api_secret: &str,
        max_slots: u32,
        slot_save_dir: &Path,
    ) -> Result<Child> {
        let mut cmd = Command::new(bin_path);
        cmd.arg("-m")
            .arg(model_path)
            .arg("--port")
            .arg(port.to_string())
            .arg("--host")
            .arg("127.0.0.1")
            .arg("--parallel")
            .arg(max_slots.max(1).to_string())
            .arg("--slots")
            .arg("--slot-save-path")
            .arg(slot_save_dir)
            .arg("--cache-reuse")
            .arg("0")
            .arg("--no-webui")
            .arg("--log-disable")
            .env("LLAMA_API_KEY", api_secret)
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .kill_on_drop(true);
        #[cfg(unix)]
        cmd.process_group(0);
        cmd.spawn().with_context(|| {
            format!(
                "failed to spawn llama-server binary {} with model {}",
                bin_path.display(),
                model_path.display()
            )
        })
    }

    async fn probe_health(&self) -> HealthState {
        let url = format!("{}/health", self.endpoint);
        let mut req = self.client.get(&url).timeout(Duration::from_secs(2));
        if let Some(sec) = self.api_secret.lock().await.clone() {
            req = req.bearer_auth(sec);
        }
        let resp = match req.send().await {
            Ok(r) => r,
            Err(e) => return HealthState::Unreachable(e.to_string()),
        };

        let status = resp.status();
        let body = resp.text().await.unwrap_or_default();
        if status.is_success() {
            HealthState::Ready
        } else if status == StatusCode::SERVICE_UNAVAILABLE {
            HealthState::Loading(body)
        } else {
            HealthState::Unhealthy(status, body)
        }
    }

    pub async fn check_ready(&self) -> Result<()> {
        match self.probe_health().await {
            HealthState::Ready => Ok(()),
            HealthState::Loading(body) => bail!(
                "llama-server at {} is not ready yet (HTTP 503 loading model): {}",
                self.endpoint,
                body.trim()
            ),
            HealthState::Unhealthy(status, body) => bail!(
                "llama-server health check at {}/health failed with HTTP {}: {}",
                self.endpoint,
                status,
                body.trim()
            ),
            HealthState::Unreachable(err) => {
                bail!("llama-server at {} is unreachable: {}", self.endpoint, err)
            }
        }
    }

    pub async fn wait_until_ready(&self, timeout: Duration, retry_unreachable: bool) -> Result<()> {
        let deadline = Instant::now() + timeout;

        loop {
            {
                let mut child_guard = self.child.lock().await;
                if let Some(child) = child_guard.as_mut() {
                    if let Some(status) = child.try_wait()? {
                        bail!(
                            "managed llama-server process exited before becoming ready (exit status: {})",
                            status
                        );
                    }
                }
            }

            let last_err = match self.probe_health().await {
                HealthState::Ready => return Ok(()),
                HealthState::Loading(body) => {
                    format!("HTTP 503 loading model ({})", body.trim())
                }
                HealthState::Unreachable(err) => {
                    if !retry_unreachable {
                        bail!("llama-server at {} is unreachable: {}", self.endpoint, err);
                    }
                    format!("unreachable ({})", err)
                }
                HealthState::Unhealthy(status, body) => {
                    bail!(
                        "llama-server health check at {}/health failed with HTTP {}: {}",
                        self.endpoint,
                        status,
                        body.trim()
                    );
                }
            };

            if Instant::now() >= deadline {
                bail!(
                    "llama-server at {} did not become ready within {}s (last state: {})",
                    self.endpoint,
                    timeout.as_secs(),
                    last_err
                );
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    }

    pub async fn erase_slot(&self, slot_id: u32) -> Result<()> {
        if !self.require_slot_erase {
            return Ok(());
        }
        let url = format!("{}/slots/{}?action=erase", self.endpoint, slot_id);
        let backoffs_ms: &[u64] = &[50, 100, 150, 250, 350, 500, 600];
        let mut attempt = 0usize;
        loop {
            let mut req = self.client.post(&url).timeout(Duration::from_secs(2));
            if let Some(sec) = self.api_secret.lock().await.clone() {
                req = req.bearer_auth(sec);
            }
            let resp = req.send().await.context("slot erase HTTP call failed")?;
            let status = resp.status();
            if status.is_success() {
                return Ok(());
            }
            let body = resp.text().await.unwrap_or_default();
            let is_slot_busy = (status == StatusCode::BAD_REQUEST
                || status == StatusCode::CONFLICT)
                && body.to_ascii_lowercase().contains("slot is processing");
            if is_slot_busy && attempt < backoffs_ms.len() {
                tokio::time::sleep(Duration::from_millis(backoffs_ms[attempt])).await;
                attempt += 1;
                continue;
            }
            bail!("slot erase returned HTTP {} ({})", status, body.trim());
        }
    }

    pub async fn kill_child(&self) {
        let mut guard = self.child.lock().await;
        if let Some(mut c) = guard.take() {
            let _ = c.kill().await;
            let _ = c.wait().await;
        }
    }

    pub fn is_quarantined(&self) -> bool {
        self.quarantined.load(Ordering::SeqCst)
    }

    pub async fn handle_slot_cleanup(&self, slot_id: u32) -> Result<()> {
        let observed_gen = self.child_generation.load(Ordering::SeqCst);
        self.handle_slot_cleanup_with_gen(slot_id, observed_gen)
            .await
    }

    async fn handle_slot_cleanup_with_gen(&self, slot_id: u32, observed_gen: u64) -> Result<()> {
        if let Err(e) = self.erase_slot(slot_id).await {
            let _respawn_guard = self.respawn_lock.lock().await;
            let current_gen = self.child_generation.load(Ordering::SeqCst);
            if current_gen != observed_gen {
                // Another slot already handled this generation failure and spawned a fresh child.
                if self.is_quarantined() {
                    bail!("backend quarantined by prior slot cleanup failure");
                }
                return Ok(());
            }
            if let Some((bin_path, model_path, port, ready_timeout)) = &self.managed_spec {
                self.child_generation.fetch_add(1, Ordering::SeqCst);
                self.kill_child().await;
                let new_secret = generate_api_secret();
                *self.api_secret.lock().await = Some(new_secret.clone());
                let slot_dir = match self.slot_save_dir.clone() {
                    Some(d) => {
                        if !d.exists() {
                            std::fs::create_dir_all(&d)
                                .context("recreate llama slot-save-path directory")?;
                        }
                        d
                    }
                    None => create_slot_save_dir()?,
                };
                match Self::spawn_process(
                    bin_path,
                    model_path,
                    *port,
                    &new_secret,
                    self.max_slots,
                    &slot_dir,
                ) {
                    Ok(new_child) => {
                        *self.child.lock().await = Some(new_child);
                        if let Err(re) = self.wait_until_ready(*ready_timeout, true).await {
                            self.quarantined.store(true, Ordering::SeqCst);
                            self.kill_child().await;
                            bail!("slot erase failed ({e}); respawn readiness failed ({re})");
                        }
                        self.quarantined.store(false, Ordering::SeqCst);
                        return Ok(());
                    }
                    Err(se) => {
                        self.quarantined.store(true, Ordering::SeqCst);
                        bail!("slot erase failed ({e}); respawn failed ({se})");
                    }
                }
            }
            self.quarantined.store(true, Ordering::SeqCst);
            return Err(e);
        }
        Ok(())
    }
}

fn finish_reason_from_value(v: &serde_json::Value) -> String {
    if v.get("stopped_limit")
        .and_then(|x| x.as_bool())
        .unwrap_or(false)
    {
        "length".to_string()
    } else {
        "stop".to_string()
    }
}

fn extract_error_message(v: &serde_json::Value) -> Option<String> {
    let err = v.get("error")?;
    if let Some(s) = err.as_str() {
        return Some(s.to_string());
    }
    if let Some(m) = err.get("message").and_then(|x| x.as_str()) {
        return Some(m.to_string());
    }
    Some(err.to_string())
}

fn extract_predicted_tokens(v: &serde_json::Value) -> Option<u32> {
    v.get("tokens_predicted")
        .or_else(|| v.pointer("/timings/predicted_n"))
        .or_else(|| v.pointer("/usage/completion_tokens"))
        .and_then(|x| x.as_u64())
        .and_then(|n| u32::try_from(n).ok())
}

fn push_utf8_bytes(raw_buf: &mut Vec<u8>, incoming: &[u8], out: &mut String) {
    raw_buf.extend_from_slice(incoming);
    loop {
        match std::str::from_utf8(raw_buf) {
            Ok(s) => {
                out.push_str(s);
                raw_buf.clear();
                break;
            }
            Err(e) => {
                let valid = e.valid_up_to();
                if valid > 0 {
                    if let Ok(prefix) = std::str::from_utf8(&raw_buf[..valid]) {
                        out.push_str(prefix);
                    }
                }
                match e.error_len() {
                    Some(bad_len) => {
                        out.push('\u{FFFD}');
                        raw_buf.drain(..valid + bad_len);
                    }
                    None => {
                        // Incomplete trailing UTF-8 sequence; preserve bytes for next chunk.
                        if valid > 0 {
                            raw_buf.drain(..valid);
                        }
                        break;
                    }
                }
            }
        }
    }
}

async fn wait_cancelled(cancel_rx: &mut tokio::sync::watch::Receiver<bool>) {
    if *cancel_rx.borrow() {
        return;
    }
    while cancel_rx.changed().await.is_ok() {
        if *cancel_rx.borrow() {
            return;
        }
    }
    std::future::pending::<()>().await;
}

impl LlamaServerBackend {
    async fn prepare_dev_prompt_tokens(&self, messages: &[ChatMessage]) -> Result<Vec<i64>> {
        let secret = self.api_secret.lock().await.clone();

        // 1. Try llama-server /apply-template; fall back to plain role formatting if unavailable.
        let mut rendered: Option<String> = None;
        let mut tpl_req = self
            .client
            .post(format!("{}/apply-template", self.endpoint))
            .timeout(Duration::from_secs(10))
            .json(&serde_json::json!({ "messages": messages }));
        if let Some(sec) = secret.as_deref() {
            tpl_req = tpl_req.bearer_auth(sec);
        }
        if let Ok(resp) = tpl_req.send().await {
            if resp.status().is_success() {
                if let Ok(v) = resp.json::<serde_json::Value>().await {
                    if let Some(p) = v.get("prompt").and_then(|x| x.as_str()) {
                        if !p.trim().is_empty() {
                            rendered = Some(p.to_string());
                        }
                    }
                }
            }
        }
        let prompt_text = rendered.unwrap_or_else(|| {
            let mut s = String::new();
            for m in messages {
                s.push_str(&m.role);
                s.push_str(": ");
                s.push_str(&m.content);
                s.push('\n');
            }
            s.push_str("assistant: ");
            s
        });

        // 2. Tokenize via llama-server /tokenize to obtain real model token IDs.
        let mut tok_req = self
            .client
            .post(format!("{}/tokenize", self.endpoint))
            .timeout(Duration::from_secs(10))
            .json(&serde_json::json!({
                "content": prompt_text,
                "add_special": true,
                "parse_special": true,
                "with_pieces": false,
            }));
        if let Some(sec) = secret.as_deref() {
            tok_req = tok_req.bearer_auth(sec);
        }
        let tok_resp = tok_req
            .send()
            .await
            .context("llama-server /tokenize request failed")?;
        if !tok_resp.status().is_success() {
            let status = tok_resp.status();
            let body = tok_resp.text().await.unwrap_or_default();
            bail!(
                "llama-server /tokenize returned HTTP {}: {}",
                status,
                body.trim()
            );
        }
        let tok_json: serde_json::Value = tok_resp
            .json()
            .await
            .context("invalid JSON from llama-server /tokenize")?;
        let tokens: Vec<i64> = tok_json
            .get("tokens")
            .and_then(|x| x.as_array())
            .map(|arr| arr.iter().filter_map(|v| v.as_i64()).collect())
            .unwrap_or_default();
        if tokens.is_empty() {
            bail!("llama-server /tokenize returned empty token list");
        }
        Ok(tokens)
    }

    async fn acquire_slot(&self) -> Result<(SlotGuard, u64)> {
        let permit = Arc::clone(&self.slot_sem)
            .acquire_owned()
            .await
            .map_err(|_| anyhow::anyhow!("llama slot pool closed"))?;
        let slot_id = self
            .free_slots
            .lock()
            .map_err(|_| anyhow::anyhow!("llama slot pool poisoned"))?
            .pop()
            .ok_or_else(|| anyhow::anyhow!("no clean llama slots remaining"))?;
        let generation = self.child_generation.load(Ordering::SeqCst);
        self.active_slots.fetch_add(1, Ordering::SeqCst);
        Ok((
            SlotGuard {
                _permit: permit,
                slot_id,
                free_slots: Arc::clone(&self.free_slots),
                quarantined: Arc::clone(&self.quarantined),
                cleaned: false,
                active_slots: Arc::clone(&self.active_slots),
            },
            generation,
        ))
    }
}

impl InferenceBackend for LlamaServerBackend {
    fn models(&self) -> Vec<NodeModelInfo> {
        vec![NodeModelInfo {
            model_id: self.model_id.clone(),
            state: if self.is_quarantined() {
                NodeModelState::Failed
            } else {
                NodeModelState::Loaded
            },
            active_slots: self.active_slots.load(Ordering::SeqCst),
            max_slots: if self.is_quarantined() {
                0
            } else {
                self.max_slots
            },
            verified_capacity_bytes: 0,
            updated_at: Utc::now().to_rfc3339(),
        }]
    }

    async fn shutdown(&self) {
        self.kill_child().await;
    }

    fn is_quarantined(&self) -> bool {
        LlamaServerBackend::is_quarantined(self)
    }

    async fn generate(&self, req: InferenceRequest, tx: mpsc::Sender<BackendChunk>) -> Result<()> {
        let (_cancel_tx, cancel_rx) = tokio::sync::watch::channel(false);
        self.generate_cancellable(req, tx, cancel_rx).await
    }

    async fn generate_cancellable(
        &self,
        req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
        mut cancel_rx: tokio::sync::watch::Receiver<bool>,
    ) -> Result<()> {
        if *cancel_rx.borrow() {
            return Ok(());
        }
        if self.is_quarantined() {
            let _ = tx
                .send(BackendChunk::Error(
                    "local model quarantined pending reload after slot cleanup failure".into(),
                ))
                .await;
            return Ok(());
        }
        let prompt_tokens = if req.tokenization_verified {
            req.input_token_ids.clone()
        } else if self.allow_unverified_prompt && !req.dev_messages.is_empty() {
            match self.prepare_dev_prompt_tokens(&req.dev_messages).await {
                Ok(toks) => toks,
                Err(_) => {
                    let _ = tx
                        .send(BackendChunk::Error(
                            "dev prompt tokenization failed via llama-server".into(),
                        ))
                        .await;
                    return Ok(());
                }
            }
        } else {
            let _ = tx
                .send(BackendChunk::Error(
                    "refusing llama.cpp inference: tokenization is unverified or synthetic".into(),
                ))
                .await;
            return Ok(());
        };

        let (mut slot_guard, observed_gen) = tokio::select! {
            res = self.acquire_slot() => res?,
            _ = wait_cancelled(&mut cancel_rx) => return Ok(()),
        };
        let slot_id = slot_guard.slot_id;

        // B5: Enforce cache_prompt=false and feed exact server-verified input_token_ids (or dev-tokenized IDs when explicitly enabled)
        let mut body = serde_json::json!({
            "prompt": prompt_tokens,
            "n_predict": req.max_tokens,
            "temperature": req.temperature,
            "top_p": req.top_p,
            "stop": req.stop,
            "stream": true,
            "cache_prompt": false,
            "id_slot": slot_id,
        });
        if let Some(seed) = req.seed {
            if let Some(obj) = body.as_object_mut() {
                obj.insert("seed".to_string(), serde_json::json!(seed));
            }
        }
        let mut post = self
            .client
            .post(format!("{}/completion", self.endpoint))
            .json(&body);
        if let Some(sec) = self.api_secret.lock().await.clone() {
            post = post.bearer_auth(sec);
        }

        let resp = tokio::select! {
            r = post.send() => match r {
                Ok(r) if r.status().is_success() => r,
                Ok(r) => {
                    let status = r.status();
                    drop(r);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "llama-server returned HTTP {}",
                            status.as_u16()
                        )))
                        .await;
                    return Ok(());
                }
                Err(_) => {
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error("llama-server unreachable".into()))
                        .await;
                    return Ok(());
                }
            },
            _ = wait_cancelled(&mut cancel_rx) => {
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                return Ok(());
            }
        };

        let is_json = resp
            .headers()
            .get(reqwest::header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok())
            .map(|ct| ct.contains("application/json"))
            .unwrap_or(false);

        if is_json {
            if resp
                .content_length()
                .is_some_and(|len| len as usize > MAX_JSON_RESPONSE_BYTES)
            {
                drop(resp);
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server response exceeded size limit".into(),
                    ))
                    .await;
                return Ok(());
            }
            let text = tokio::select! {
                t = resp.text() => match t {
                    Ok(t) => t,
                    Err(_) => {
                        if self
                            .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                            .await
                            .is_ok()
                        {
                            slot_guard.cleaned = true;
                        }
                        let _ = tx
                            .send(BackendChunk::Error(
                                "failed reading llama-server JSON response".into(),
                            ))
                            .await;
                        return Ok(());
                    }
                },
                _ = wait_cancelled(&mut cancel_rx) => {
                    // `resp.text()` future owns `resp` and was dropped by select! before cleanup runs.
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    return Ok(());
                }
            };
            if text.len() > MAX_JSON_RESPONSE_BYTES {
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server response exceeded size limit".into(),
                    ))
                    .await;
                return Ok(());
            }
            let v: serde_json::Value = match serde_json::from_str(&text) {
                Ok(v) => v,
                Err(_) => {
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error("invalid JSON from llama-server".into()))
                        .await;
                    return Ok(());
                }
            };
            if extract_error_message(&v).is_some() {
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server returned inference error".into(),
                    ))
                    .await;
                return Ok(());
            }
            if let Some(c) = v.get("content").and_then(|x| x.as_str()) {
                if !c.is_empty() && tx.send(BackendChunk::Delta(c.to_string())).await.is_err() {
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    return Ok(());
                }
            }
            if v.get("stop").and_then(|x| x.as_bool()) != Some(true) {
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server JSON response missing terminal stop=true".to_string(),
                    ))
                    .await;
                return Ok(());
            }
            if self
                .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                .await
                .is_err()
            {
                let _ = tx
                    .send(BackendChunk::Error("slot cleanup failed".into()))
                    .await;
                return Ok(());
            }
            slot_guard.cleaned = true;
            if let Some(toks) = extract_predicted_tokens(&v) {
                let _ = tx.send(BackendChunk::TokenCount(toks)).await;
            }
            let _ = tx
                .send(BackendChunk::Done {
                    finish_reason: finish_reason_from_value(&v),
                })
                .await;
            return Ok(());
        }

        let mut stream = resp.bytes_stream();
        let mut raw_buf = Vec::<u8>::new();
        let mut buf = String::new();
        loop {
            let item = tokio::select! {
                it = stream.next() => match it {
                    Some(v) => v,
                    None => break,
                },
                _ = wait_cancelled(&mut cancel_rx) => {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    return Ok(());
                }
            };
            let bytes = match item {
                Ok(b) => b,
                Err(_) => {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error(
                            "llama-server stream transport error".into(),
                        ))
                        .await;
                    return Ok(());
                }
            };
            if raw_buf.len() + buf.len() + bytes.len() > MAX_SSE_BUFFER_BYTES {
                drop(stream);
                if self
                    .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                    .await
                    .is_ok()
                {
                    slot_guard.cleaned = true;
                }
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server SSE line exceeded maximum size".into(),
                    ))
                    .await;
                return Ok(());
            }
            push_utf8_bytes(&mut raw_buf, &bytes, &mut buf);
            while let Some(pos) = buf.find('\n') {
                let line = buf[..pos].trim().to_string();
                buf.drain(..=pos);
                if line.is_empty()
                    || line.starts_with(':')
                    || line.starts_with("event:")
                    || line.starts_with("id:")
                    || line.starts_with("retry:")
                {
                    continue;
                }
                let Some(rest) = line.strip_prefix("data:") else {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error(
                            "malformed SSE line from llama-server".into(),
                        ))
                        .await;
                    return Ok(());
                };
                let rest = rest.trim();
                if rest == "[DONE]" {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error(
                            "llama-server stream ended with [DONE] without terminal stop=true event"
                                .to_string(),
                        ))
                        .await;
                    return Ok(());
                }
                let v = match serde_json::from_str::<serde_json::Value>(rest) {
                    Ok(v) => v,
                    Err(_) => {
                        drop(stream);
                        if self
                            .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                            .await
                            .is_ok()
                        {
                            slot_guard.cleaned = true;
                        }
                        let _ = tx
                            .send(BackendChunk::Error(
                                "malformed SSE JSON from llama-server".into(),
                            ))
                            .await;
                        return Ok(());
                    }
                };
                if extract_error_message(&v).is_some() {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_ok()
                    {
                        slot_guard.cleaned = true;
                    }
                    let _ = tx
                        .send(BackendChunk::Error(
                            "llama-server stream returned error".into(),
                        ))
                        .await;
                    return Ok(());
                }
                if let Some(c) = v.get("content").and_then(|x| x.as_str()) {
                    if !c.is_empty() && tx.send(BackendChunk::Delta(c.to_string())).await.is_err() {
                        drop(stream);
                        if self
                            .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                            .await
                            .is_ok()
                        {
                            slot_guard.cleaned = true;
                        }
                        return Ok(());
                    }
                }
                if v.get("stop").and_then(|x| x.as_bool()) == Some(true) {
                    drop(stream);
                    if self
                        .handle_slot_cleanup_with_gen(slot_id, observed_gen)
                        .await
                        .is_err()
                    {
                        let _ = tx
                            .send(BackendChunk::Error("slot cleanup failed".into()))
                            .await;
                        return Ok(());
                    }
                    slot_guard.cleaned = true;
                    if let Some(toks) = extract_predicted_tokens(&v) {
                        let _ = tx.send(BackendChunk::TokenCount(toks)).await;
                    }
                    let _ = tx
                        .send(BackendChunk::Done {
                            finish_reason: finish_reason_from_value(&v),
                        })
                        .await;
                    return Ok(());
                }
            }
        }
        drop(stream);
        if self
            .handle_slot_cleanup_with_gen(slot_id, observed_gen)
            .await
            .is_ok()
        {
            slot_guard.cleaned = true;
        }
        let _ = tx
            .send(BackendChunk::Error(
                "llama-server stream ended prematurely without terminal stop=true event"
                    .to_string(),
            ))
            .await;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    #[tokio::test]
    async fn test_slot_guard_drop_uncleaned_quarantines_and_skips_cascade() {
        let (_sem, free) = LlamaServerBackend::init_slot_pool(2);
        let quar = Arc::new(AtomicBool::new(false));
        let active = Arc::new(AtomicU32::new(1));
        {
            let permit = Arc::clone(&_sem).acquire_owned().await.unwrap();
            let sid = free.lock().unwrap().pop().unwrap();
            let mut guard = SlotGuard {
                _permit: permit,
                slot_id: sid,
                free_slots: Arc::clone(&free),
                quarantined: Arc::clone(&quar),
                cleaned: true,
                active_slots: Arc::clone(&active),
            };
            guard.cleaned = false;
            drop(guard);
        }
        assert!(quar.load(Ordering::SeqCst));
        assert_eq!(free.lock().unwrap().len(), 1);
        assert_eq!(active.load(Ordering::SeqCst), 0);

        // Remote non-loopback --llama-url must be rejected
        assert!(validate_llama_url("http://192.168.1.50:8081").is_err());
        assert!(validate_llama_url("http://127.0.0.1:8081").is_ok());
        assert!(validate_llama_url("http://[::1]:8081").is_ok());
        assert!(validate_llama_url("http://localhost:8081").is_ok());
    }

    #[tokio::test]
    async fn test_slot_erase_and_cache_prompt_false_enforced() {
        let erased = Arc::new(AtomicBool::new(false));
        let saw_cache_false = Arc::new(AtomicBool::new(false));
        let fail_erase = Arc::new(AtomicBool::new(false));

        let er = erased.clone();
        let sc = saw_cache_false.clone();
        let fe = fail_erase.clone();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut s, _)) = listener.accept().await else {
                    break;
                };
                let er = er.clone();
                let sc = sc.clone();
                let fe = fe.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 8192];
                    let n = s.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]);
                    assert!(
                        req.contains("Authorization: Bearer sec123")
                            || req.contains("authorization: Bearer sec123")
                    );
                    if req.starts_with("POST /completion ") {
                        if req.contains("\"cache_prompt\":false") {
                            sc.store(true, Ordering::SeqCst);
                        }
                        let body = r#"{"content":"ok","stop":true}"#;
                        let resp = format!(
                            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                            body.len(),
                            body
                        );
                        let _ = s.write_all(resp.as_bytes()).await;
                    } else if req.starts_with("POST /slots/0?action=erase ") {
                        if fe.load(Ordering::SeqCst) {
                            let _ = s.write_all(b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await;
                        } else {
                            er.store(true, Ordering::SeqCst);
                            let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}").await;
                        }
                    }
                });
            }
        });

        let bk = LlamaServerBackend::connect_existing_strict(
            format!("http://{addr}"),
            "cordova-chat-small-v1".into(),
            "sec123".into(),
        );
        let (tx, mut rx) = mpsc::channel(8);
        bk.generate(
            InferenceRequest {
                model_id: "cordova-chat-small-v1".into(),
                input_token_ids: vec![1, 2],
                tokenization_verified: true,
                dev_messages: vec![],
                max_tokens: 8,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
                seed: None,
            },
            tx,
        )
        .await
        .unwrap();
        let mut saw_done = false;
        while let Some(c) = rx.recv().await {
            if matches!(c, BackendChunk::Done { .. }) {
                saw_done = true;
            }
        }
        assert!(saw_done);
        assert!(saw_cache_false.load(Ordering::SeqCst));
        assert!(erased.load(Ordering::SeqCst));
        assert!(!bk.is_quarantined());

        // Inject erase failure -> quarantine & error
        fail_erase.store(true, Ordering::SeqCst);
        let (tx2, mut rx2) = mpsc::channel(8);
        bk.generate(
            InferenceRequest {
                model_id: "cordova-chat-small-v1".into(),
                input_token_ids: vec![1, 2],
                tokenization_verified: true,
                dev_messages: vec![],
                max_tokens: 8,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
                seed: None,
            },
            tx2,
        )
        .await
        .unwrap();
        let mut saw_err = false;
        while let Some(c) = rx2.recv().await {
            if matches!(c, BackendChunk::Error(_)) {
                saw_err = true;
            }
        }
        assert!(saw_err);
        assert!(bk.is_quarantined());
        srv.abort();
    }

    #[tokio::test]
    async fn test_multislot_split_utf8_and_cancel_erases_slot() {
        let seen_slots = Arc::new(StdMutex::new(Vec::<u32>::new()));
        let erased_slots = Arc::new(StdMutex::new(Vec::<u32>::new()));
        let seen_c = seen_slots.clone();
        let erased_c = erased_slots.clone();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut s, _)) = listener.accept().await else {
                    break;
                };
                let seen_c = seen_c.clone();
                let erased_c = erased_c.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 8192];
                    let n = s.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]).to_string();
                    if req.starts_with("POST /completion ") {
                        let slot_val = req
                            .split("\"id_slot\":")
                            .nth(1)
                            .and_then(|rest| rest.trim_start().split([',', '}']).next())
                            .and_then(|num| num.trim().parse::<u32>().ok())
                            .unwrap_or(99);
                        seen_c.lock().unwrap().push(slot_val);

                        if slot_val == 0 {
                            // Slow stream on slot 0 that will be cancelled mid-flight
                            let _ = s
                                .write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n")
                                .await;
                            // Split 4-byte emoji (🦀 = F0 9F A6 80) across two writes!
                            let prefix = b"data: {\"content\":\"";
                            let emoji = "🦀".as_bytes();
                            let suffix = b"\",\"stop\":false}\n\n";
                            let mut part1 = Vec::new();
                            part1.extend_from_slice(prefix);
                            part1.extend_from_slice(&emoji[..2]);
                            let _ = s.write_all(&part1).await;
                            let _ = s.flush().await;
                            tokio::time::sleep(Duration::from_millis(30)).await;
                            let mut part2 = Vec::new();
                            part2.extend_from_slice(&emoji[2..]);
                            part2.extend_from_slice(suffix);
                            let _ = s.write_all(&part2).await;
                            let _ = s.flush().await;
                            tokio::time::sleep(Duration::from_secs(5)).await;
                        } else {
                            // Slot 1 completes immediately with tokens_predicted=7
                            let body = r#"{"content":"done","stop":true,"tokens_predicted":7}"#;
                            let resp = format!(
                                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                body.len(),
                                body
                            );
                            let _ = s.write_all(resp.as_bytes()).await;
                        }
                    } else if let Some(rest) = req.strip_prefix("POST /slots/") {
                        if let Some(id_str) = rest.split('?').next() {
                            if let Ok(sid) = id_str.parse::<u32>() {
                                erased_c.lock().unwrap().push(sid);
                            }
                        }
                        let _ = s
                            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                            .await;
                    }
                });
            }
        });

        let bk = Arc::new(LlamaServerBackend::connect_existing_strict(
            format!("http://{addr}"),
            "cordova-chat-small-v1".into(),
            "sec".into(),
        ));
        let req = || InferenceRequest {
            model_id: "cordova-chat-small-v1".into(),
            input_token_ids: vec![1, 2],
            tokenization_verified: true,
            dev_messages: vec![],
            max_tokens: 16,
            temperature: 0.7,
            top_p: 1.0,
            stop: vec![],
            seed: None,
        };

        // Start slot 0 cancellable request
        let (tx0, mut rx0) = mpsc::channel(8);
        let (ctx0, crx0) = tokio::sync::watch::channel(false);
        let bk0 = bk.clone();
        let req0 = req();
        let h0 = tokio::spawn(async move { bk0.generate_cancellable(req0, tx0, crx0).await });

        let first = rx0.recv().await.unwrap();
        match first {
            BackendChunk::Delta(t) => assert_eq!(t, "🦀"), // split UTF-8 decoded cleanly without U+FFFD!
            other => panic!("expected clean emoji delta, got {:?}", other),
        }

        // Concurrently run second request -> must get slot 1 without blocking on slot 0!
        let (tx1, mut rx1) = mpsc::channel(8);
        bk.generate(req(), tx1).await.unwrap();
        let mut saw_tok_count = None;
        while let Some(c) = rx1.recv().await {
            if let BackendChunk::TokenCount(n) = c {
                saw_tok_count = Some(n);
            }
        }
        assert_eq!(saw_tok_count, Some(7));

        // Cancel slot 0 and verify it erases slot 0 cleanly!
        let _ = ctx0.send(true);
        h0.await.unwrap().unwrap();

        let seen = seen_slots.lock().unwrap().clone();
        assert!(
            seen.contains(&0) && seen.contains(&1),
            "expected distinct slots 0 and 1, got {:?}",
            seen
        );
        let erased = erased_slots.lock().unwrap().clone();
        assert!(
            erased.contains(&0) && erased.contains(&1),
            "expected both slot 0 (cancelled) and slot 1 erased, got {:?}",
            erased
        );
        srv.abort();
    }

    #[tokio::test]
    async fn test_dev_unverified_prompt_passthrough_flag() {
        let saw_apply = Arc::new(AtomicBool::new(false));
        let saw_tok = Arc::new(AtomicBool::new(false));
        let saw_comp_tokens = Arc::new(AtomicBool::new(false));
        let sa = saw_apply.clone();
        let st = saw_tok.clone();
        let sc = saw_comp_tokens.clone();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut s, _)) = listener.accept().await else {
                    break;
                };
                let sa = sa.clone();
                let st = st.clone();
                let sc = sc.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 8192];
                    let n = s.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]).to_string();
                    if req.starts_with("GET /health ") {
                        let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}").await;
                    } else if req.starts_with("POST /apply-template ") {
                        sa.store(true, Ordering::SeqCst);
                        let body = r#"{"prompt":"<|User|>2+2?<|Assistant|>"}"#;
                        let resp = format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", body.len(), body);
                        let _ = s.write_all(resp.as_bytes()).await;
                    } else if req.starts_with("POST /tokenize ") {
                        st.store(true, Ordering::SeqCst);
                        let body = r#"{"tokens":[11,22,33]}"#;
                        let resp = format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", body.len(), body);
                        let _ = s.write_all(resp.as_bytes()).await;
                    } else if req.starts_with("POST /completion ") {
                        if req.contains("\"prompt\":[11,22,33]") {
                            sc.store(true, Ordering::SeqCst);
                        }
                        let body = r#"{"content":"4","stop":true,"tokens_predicted":1}"#;
                        let resp = format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", body.len(), body);
                        let _ = s.write_all(resp.as_bytes()).await;
                    } else if req.starts_with("POST /slots/") {
                        let _ = s
                            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                            .await;
                    }
                });
            }
        });

        let url = format!("http://{addr}");
        let unverified_req = || InferenceRequest {
            model_id: "deepseek-r1:1.5b".into(),
            input_token_ids: vec![100, 101],
            tokenization_verified: false,
            dev_messages: vec![ChatMessage {
                role: "user".into(),
                content: "2+2?".into(),
            }],
            max_tokens: 16,
            temperature: 0.7,
            top_p: 1.0,
            stop: vec![],
            seed: None,
        };

        // 1. Endpoint without api_key fails closed
        let cfg_no_key = LlamaConfig::from_args(
            Some(url.clone()),
            None,
            None,
            8081,
            "deepseek-r1:1.5b".into(),
            5,
        )
        .unwrap();
        assert!(LlamaServerBackend::start_from_config(&cfg_no_key)
            .await
            .is_err());

        // 2. Default fail-closed (allow_unverified_prompt=false) must refuse
        let cfg_strict = cfg_no_key
            .clone()
            .with_llama_api_key(Some("test-sec".into()));
        let bk_strict = LlamaServerBackend::start_from_config(&cfg_strict)
            .await
            .unwrap();
        let (tx1, mut rx1) = mpsc::channel(8);
        bk_strict.generate(unverified_req(), tx1).await.unwrap();
        assert!(
            matches!(rx1.recv().await, Some(BackendChunk::Error(e)) if e.contains("unverified"))
        );

        // 3. Opt-in dev flag allows /apply-template -> /tokenize -> /completion
        let cfg_dev = cfg_strict.with_dev_unverified_prompt(true);
        let bk_dev = LlamaServerBackend::start_from_config(&cfg_dev)
            .await
            .unwrap();
        let (tx2, mut rx2) = mpsc::channel(8);
        bk_dev.generate(unverified_req(), tx2).await.unwrap();
        let mut got_delta = String::new();
        let mut got_done = false;
        while let Some(c) = rx2.recv().await {
            match c {
                BackendChunk::Delta(d) => got_delta.push_str(&d),
                BackendChunk::Done { .. } => got_done = true,
                BackendChunk::Error(e) => panic!("unexpected err: {e}"),
                BackendChunk::TokenCount(_) => {}
            }
        }
        assert!(got_done);
        assert_eq!(got_delta, "4");
        assert!(saw_apply.load(Ordering::SeqCst));
        assert!(saw_tok.load(Ordering::SeqCst));
        assert!(saw_comp_tokens.load(Ordering::SeqCst));
        srv.abort();
    }

    #[tokio::test]
    async fn test_generation_mismatch_skips_cascade_and_no_redirect_follow() {
        // 1. Stale child generation skips redundant kill/quarantine
        let bk = LlamaServerBackend::connect_existing_strict(
            "http://127.0.0.1:9".into(),
            "cordova-chat-small-v1".into(),
            "sec".into(),
        );
        bk.child_generation.store(2, Ordering::SeqCst);
        bk.handle_slot_cleanup_with_gen(0, 1).await.unwrap();
        assert!(!bk.is_quarantined());

        // 2. Loopback client does not follow 302 redirects
        let redir_hit = Arc::new(AtomicBool::new(false));
        let rh = redir_hit.clone();
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            while let Ok((mut s, _)) = listener.accept().await {
                let rh = rh.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 2048];
                    let n = s.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]);
                    if req.starts_with("GET /redirected") {
                        rh.store(true, Ordering::SeqCst);
                        let _ = s
                            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
                            .await;
                    } else {
                        let _ = s.write_all(b"HTTP/1.1 302 Found\r\nLocation: /redirected\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await;
                    }
                });
            }
        });
        let client = build_loopback_client().unwrap();
        let resp = client
            .get(format!("http://{addr}/health"))
            .send()
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::FOUND);
        assert!(!redir_hit.load(Ordering::SeqCst));
        srv.abort();
    }

    #[tokio::test]
    async fn test_erase_slot_retries_on_processing_and_forwards_seed() {
        let erase_calls = Arc::new(AtomicU32::new(0));
        let seen_seed = Arc::new(StdMutex::new(None::<i64>));
        let stream_closed_before_erase = Arc::new(AtomicBool::new(false));
        let stream_active = Arc::new(AtomicBool::new(false));

        let ec = erase_calls.clone();
        let ss = seen_seed.clone();
        let scbe = stream_closed_before_erase.clone();
        let sa = stream_active.clone();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut s, _)) = listener.accept().await else {
                    break;
                };
                let ec = ec.clone();
                let ss = ss.clone();
                let scbe = scbe.clone();
                let sa = sa.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 4096];
                    let n = s.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]).to_string();
                    if req.starts_with("POST /completion ") {
                        if let Some(idx) = req.find("\r\n\r\n") {
                            let body = &req[idx + 4..];
                            if let Ok(v) = serde_json::from_str::<serde_json::Value>(body) {
                                *ss.lock().unwrap() = v.get("seed").and_then(|x| x.as_i64());
                            }
                        }
                        sa.store(true, Ordering::SeqCst);
                        let _ = s
                            .write_all(
                                b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\ndata: {\"content\":\"ok\",\"stop\":true,\"tokens_predicted\":1}\n\n",
                            )
                            .await;
                        let _ = s.shutdown().await;
                        sa.store(false, Ordering::SeqCst);
                    } else if req.starts_with("POST /slots/") {
                        if !sa.load(Ordering::SeqCst) {
                            scbe.store(true, Ordering::SeqCst);
                        }
                        let attempt = ec.fetch_add(1, Ordering::SeqCst);
                        if attempt < 2 {
                            let body = r#"{"error":{"message":"Slot is processing"}}"#;
                            let code = if attempt == 0 {
                                "400 Bad Request"
                            } else {
                                "409 Conflict"
                            };
                            let resp = format!(
                                "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                code,
                                body.len(),
                                body
                            );
                            let _ = s.write_all(resp.as_bytes()).await;
                        } else {
                            let _ = s
                                .write_all(
                                    b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}",
                                )
                                .await;
                        }
                    }
                });
            }
        });

        let bk = LlamaServerBackend::connect_existing_strict(
            format!("http://{addr}"),
            "cordova-chat-small-v1".into(),
            "sec".into(),
        );
        let (tx, mut rx) = mpsc::channel(8);
        bk.generate(
            InferenceRequest {
                model_id: "cordova-chat-small-v1".into(),
                input_token_ids: vec![1, 2],
                tokenization_verified: true,
                dev_messages: vec![],
                max_tokens: 8,
                temperature: 0.0,
                top_p: 1.0,
                stop: vec![],
                seed: Some(424242),
            },
            tx,
        )
        .await
        .unwrap();

        let mut saw_done = false;
        while let Some(c) = rx.recv().await {
            if matches!(c, BackendChunk::Done { .. }) {
                saw_done = true;
            }
        }
        assert!(saw_done);
        assert!(!bk.is_quarantined());
        assert_eq!(erase_calls.load(Ordering::SeqCst), 3);
        assert!(stream_closed_before_erase.load(Ordering::SeqCst));
        assert_eq!(*seen_seed.lock().unwrap(), Some(424242));
        srv.abort();
    }
}
