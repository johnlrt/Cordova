#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use chrono::Utc;
use cordova_contracts::{NodeModel, NodeModelState};
use futures_util::StreamExt;
use rand::RngCore;
use reqwest::{Client, StatusCode, Url};
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::process::{Child, Command};
use tokio::sync::{mpsc, Mutex};

pub type NodeModelInfo = NodeModel;

#[derive(Debug, Clone)]
pub struct InferenceRequest {
    pub model_id: String,
    pub input_token_ids: Vec<i64>,
    pub tokenization_verified: bool,
    pub max_tokens: u32,
    pub temperature: f64,
    pub top_p: f64,
    pub stop: Vec<String>,
}

#[derive(Debug, Clone)]
pub enum BackendChunk {
    Delta(String),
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
        let words = [
            "Hello",
            " from",
            " Cordova",
            " Rust",
            " node",
            " (",
            &req.model_id,
            ")!",
        ];
        for w in words {
            if tx.send(BackendChunk::Delta(w.to_string())).await.is_err() {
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

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LlamaConfig {
    pub mode: LlamaMode,
    pub model_id: String,
    pub ready_timeout: Duration,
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
        })
    }
}

pub fn validate_llama_url(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    let parsed = Url::parse(trimmed).with_context(|| {
        format!(
            "invalid --llama-url {:?}: expected http:// or https:// URL (for example http://127.0.0.1:8081)",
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
    if parsed.host_str().unwrap_or_default().is_empty() {
        bail!("invalid --llama-url {:?}: missing host", raw);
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

pub struct LlamaServerBackend {
    pub endpoint: String,
    pub model_id: String,
    client: Client,
    api_secret: Mutex<Option<String>>,
    managed_spec: Option<(PathBuf, PathBuf, u16, Duration)>,
    child: Mutex<Option<Child>>,
    respawn_lock: Mutex<()>,
    require_slot_erase: bool,
    quarantined: Arc<AtomicBool>,
}

fn generate_api_secret() -> String {
    let mut key_bytes = [0u8; 32];
    rand::thread_rng().fill_bytes(&mut key_bytes);
    hex::encode(key_bytes)
}

impl LlamaServerBackend {
    pub fn connect_existing(endpoint: String, model_id: String) -> Self {
        Self {
            endpoint: endpoint.trim_end_matches('/').to_string(),
            model_id,
            client: Client::new(),
            api_secret: Mutex::new(None),
            managed_spec: None,
            child: Mutex::new(None),
            respawn_lock: Mutex::new(()),
            require_slot_erase: false,
            quarantined: Arc::new(AtomicBool::new(false)),
        }
    }

    pub fn connect_existing_strict(endpoint: String, model_id: String, api_secret: String) -> Self {
        Self {
            endpoint: endpoint.trim_end_matches('/').to_string(),
            model_id,
            client: Client::new(),
            api_secret: Mutex::new(Some(api_secret)),
            managed_spec: None,
            child: Mutex::new(None),
            respawn_lock: Mutex::new(()),
            require_slot_erase: true,
            quarantined: Arc::new(AtomicBool::new(false)),
        }
    }

    pub async fn start_from_config(cfg: &LlamaConfig) -> Result<Self> {
        match &cfg.mode {
            LlamaMode::Endpoint { url } => {
                let bk = Self::connect_existing(url.clone(), cfg.model_id.clone());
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

                let child = Self::spawn_process(bin_path, model_path, actual_port, &api_secret)?;
                let bk = Self {
                    endpoint: format!("http://127.0.0.1:{}", actual_port),
                    model_id: cfg.model_id.clone(),
                    client: Client::new(),
                    api_secret: Mutex::new(Some(api_secret)),
                    managed_spec: Some((
                        bin_path.clone(),
                        model_path.clone(),
                        actual_port,
                        cfg.ready_timeout,
                    )),
                    child: Mutex::new(Some(child)),
                    respawn_lock: Mutex::new(()),
                    require_slot_erase: true,
                    quarantined: Arc::new(AtomicBool::new(false)),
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
    ) -> Result<Child> {
        Command::new(bin_path)
            .arg("-m")
            .arg(model_path)
            .arg("--port")
            .arg(port.to_string())
            .arg("--host")
            .arg("127.0.0.1")
            .arg("--api-key")
            .arg(api_secret)
            .arg("--cache-reuse")
            .arg("0")
            .arg("--no-webui")
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .kill_on_drop(true)
            .spawn()
            .with_context(|| {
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
        let mut req = self.client.post(&url).timeout(Duration::from_secs(2));
        if let Some(sec) = self.api_secret.lock().await.clone() {
            req = req.bearer_auth(sec);
        }
        let resp = req.send().await.context("slot erase HTTP call failed")?;
        if !resp.status().is_success() {
            bail!("slot erase returned HTTP {}", resp.status());
        }
        Ok(())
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
        if let Err(e) = self.erase_slot(slot_id).await {
            let _respawn_guard = self.respawn_lock.lock().await;
            self.kill_child().await;
            if let Some((bin_path, model_path, port, ready_timeout)) = &self.managed_spec {
                let new_secret = generate_api_secret();
                *self.api_secret.lock().await = Some(new_secret.clone());
                match Self::spawn_process(bin_path, model_path, *port, &new_secret) {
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

impl InferenceBackend for LlamaServerBackend {
    fn models(&self) -> Vec<NodeModelInfo> {
        vec![NodeModelInfo {
            model_id: self.model_id.clone(),
            state: if self.is_quarantined() {
                NodeModelState::Failed
            } else {
                NodeModelState::Loaded
            },
            active_slots: 0,
            max_slots: if self.is_quarantined() { 0 } else { 2 },
            verified_capacity_bytes: 0,
            updated_at: Utc::now().to_rfc3339(),
        }]
    }

    async fn generate(&self, req: InferenceRequest, tx: mpsc::Sender<BackendChunk>) -> Result<()> {
        if self.is_quarantined() {
            let _ = tx
                .send(BackendChunk::Error(
                    "local model quarantined pending reload after slot cleanup failure".into(),
                ))
                .await;
            return Ok(());
        }
        if !req.tokenization_verified {
            let _ = tx
                .send(BackendChunk::Error(format!(
                    "refusing llama.cpp inference for model {}: server tokenization is unverified or synthetic",
                    req.model_id
                )))
                .await;
            return Ok(());
        }

        // B5: Enforce cache_prompt=false and feed exact server-verified input_token_ids
        let body = serde_json::json!({
            "prompt": req.input_token_ids,
            "n_predict": req.max_tokens,
            "temperature": req.temperature,
            "top_p": req.top_p,
            "stop": req.stop,
            "stream": true,
            "cache_prompt": false,
            "id_slot": 0,
        });
        let mut post = self
            .client
            .post(format!("{}/completion", self.endpoint))
            .json(&body);
        if let Some(sec) = self.api_secret.lock().await.clone() {
            post = post.bearer_auth(sec);
        }

        let resp = match post.send().await {
            Ok(r) if r.status().is_success() => r,
            Ok(r) => {
                let status = r.status();
                let err_body = r.text().await.unwrap_or_default();
                let detail = err_body.trim();
                let msg = if detail.is_empty() {
                    format!("llama-server returned HTTP {}", status)
                } else {
                    format!("llama-server returned HTTP {}: {}", status, detail)
                };
                let _ = self.handle_slot_cleanup(0).await;
                let _ = tx.send(BackendChunk::Error(msg)).await;
                return Ok(());
            }
            Err(e) => {
                let _ = self.handle_slot_cleanup(0).await;
                let _ = tx
                    .send(BackendChunk::Error(format!(
                        "llama-server unreachable at {}: {}",
                        self.endpoint, e
                    )))
                    .await;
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
            let text = match resp.text().await {
                Ok(t) => t,
                Err(e) => {
                    let _ = self.handle_slot_cleanup(0).await;
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "failed reading llama-server JSON response: {}",
                            e
                        )))
                        .await;
                    return Ok(());
                }
            };
            let v: serde_json::Value = match serde_json::from_str(&text) {
                Ok(v) => v,
                Err(e) => {
                    let _ = self.handle_slot_cleanup(0).await;
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "invalid JSON from llama-server: {}",
                            e
                        )))
                        .await;
                    return Ok(());
                }
            };
            if let Some(err_msg) = extract_error_message(&v) {
                let _ = self.handle_slot_cleanup(0).await;
                let _ = tx
                    .send(BackendChunk::Error(format!(
                        "llama-server error: {}",
                        err_msg
                    )))
                    .await;
                return Ok(());
            }
            if let Some(c) = v.get("content").and_then(|x| x.as_str()) {
                if !c.is_empty() && tx.send(BackendChunk::Delta(c.to_string())).await.is_err() {
                    let _ = self.handle_slot_cleanup(0).await;
                    return Ok(());
                }
            }
            if v.get("stop").and_then(|x| x.as_bool()) != Some(true) {
                let _ = self.handle_slot_cleanup(0).await;
                let _ = tx
                    .send(BackendChunk::Error(
                        "llama-server JSON response missing terminal stop=true".to_string(),
                    ))
                    .await;
                return Ok(());
            }
            if let Err(e) = self.handle_slot_cleanup(0).await {
                let _ = tx
                    .send(BackendChunk::Error(format!("slot cleanup failed: {e}")))
                    .await;
                return Ok(());
            }
            let _ = tx
                .send(BackendChunk::Done {
                    finish_reason: finish_reason_from_value(&v),
                })
                .await;
            return Ok(());
        }

        let mut stream = resp.bytes_stream();
        let mut buf = String::new();
        while let Some(item) = stream.next().await {
            let bytes = match item {
                Ok(b) => b,
                Err(e) => {
                    let _ = self.handle_slot_cleanup(0).await;
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "llama-server stream error: {}",
                            e
                        )))
                        .await;
                    return Ok(());
                }
            };
            buf.push_str(&String::from_utf8_lossy(&bytes));
            while let Some(pos) = buf.find('\n') {
                let line = buf[..pos].trim().to_string();
                buf = buf[pos + 1..].to_string();
                if line.is_empty()
                    || line.starts_with(':')
                    || line.starts_with("event:")
                    || line.starts_with("id:")
                    || line.starts_with("retry:")
                {
                    continue;
                }
                let Some(rest) = line.strip_prefix("data:") else {
                    let _ = self.handle_slot_cleanup(0).await;
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "malformed SSE line from llama-server: {:?}",
                            line
                        )))
                        .await;
                    return Ok(());
                };
                let rest = rest.trim();
                if rest == "[DONE]" {
                    let _ = self.handle_slot_cleanup(0).await;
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
                    Err(e) => {
                        let _ = self.handle_slot_cleanup(0).await;
                        let _ = tx
                            .send(BackendChunk::Error(format!(
                                "malformed SSE JSON from llama-server: {}",
                                e
                            )))
                            .await;
                        return Ok(());
                    }
                };
                if let Some(err_msg) = extract_error_message(&v) {
                    let _ = self.handle_slot_cleanup(0).await;
                    let _ = tx
                        .send(BackendChunk::Error(format!(
                            "llama-server stream error: {}",
                            err_msg
                        )))
                        .await;
                    return Ok(());
                }
                if let Some(c) = v.get("content").and_then(|x| x.as_str()) {
                    if !c.is_empty() && tx.send(BackendChunk::Delta(c.to_string())).await.is_err() {
                        let _ = self.handle_slot_cleanup(0).await;
                        return Ok(());
                    }
                }
                if v.get("stop").and_then(|x| x.as_bool()) == Some(true) {
                    if let Err(e) = self.handle_slot_cleanup(0).await {
                        let _ = tx
                            .send(BackendChunk::Error(format!("slot cleanup failed: {e}")))
                            .await;
                        return Ok(());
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
        let _ = self.handle_slot_cleanup(0).await;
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
                max_tokens: 8,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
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
                max_tokens: 8,
                temperature: 0.7,
                top_p: 1.0,
                stop: vec![],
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
}
