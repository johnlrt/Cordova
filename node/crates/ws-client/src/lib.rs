#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use chrono::Utc;
use cordova_node_credentials::{redact_proxy_url, NodeConfig};
use cordova_node_hardware::{compute_hwid_hash, probe_hardware};
use cordova_node_inference::{BackendChunk, ChatMessage, InferenceBackend, InferenceRequest};
use cordova_node_model_manager::ModelManager;
use cordova_node_protocol::{
    decode_payload, is_valid_uuid_v4, parse_and_validate_frame, sanitize_error_message,
    validate_delta_text, BenchmarkSlotResult, BenchmarkStartPayload, CatalogSnapshotPayload,
    DrainPayload, Envelope, EnvelopeError, Hardware, InferenceCancelPayload, InferenceStartPayload,
    ModelCommandPayload, ModelRefPayload, NodeModelState, WelcomePayload, OUTGOING_QUEUE_MAX_BYTES,
    OUTGOING_QUEUE_MAX_FRAMES,
};
use cordova_node_proxy::{build_http_client, connect_ws_stream_with_options};
use futures_util::{SinkExt, StreamExt};
use hmac::{Hmac, Mac};
use rand::Rng;
use reqwest::Client;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::Sha256;
use std::collections::{HashMap, HashSet, VecDeque};
use std::fmt;
use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::sync::{Mutex, Notify};
use tokio_tungstenite::tungstenite::Message;
use uuid::Uuid;

type HmacSha256 = Hmac<Sha256>;
const MAX_WS_LIFETIME: Duration = Duration::from_secs(24 * 3600);
const GRACEFUL_DRAIN_TIMEOUT: Duration = Duration::from_secs(30);
const MAX_RETRY_AFTER_SECS: u64 = 60;
const MAX_SEEN_TERMINAL_ATTEMPTS: usize = 16_384;

struct BoundedSeenSet {
    max_len: usize,
    set: HashSet<String>,
    order: VecDeque<String>,
}

impl BoundedSeenSet {
    fn new(max_len: usize) -> Self {
        Self {
            max_len: max_len.max(1),
            set: HashSet::new(),
            order: VecDeque::new(),
        }
    }

    fn contains(&self, value: &str) -> bool {
        self.set.contains(value)
    }

    fn insert(&mut self, value: String) -> bool {
        if !self.set.insert(value.clone()) {
            return false;
        }
        self.order.push_back(value);
        while self.order.len() > self.max_len {
            if let Some(oldest) = self.order.pop_front() {
                self.set.remove(&oldest);
            }
        }
        true
    }
}

#[derive(Debug)]
struct RetryAfterError {
    delay: Duration,
    msg: String,
}

impl fmt::Display for RetryAfterError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.msg)
    }
}

impl std::error::Error for RetryAfterError {}

#[derive(Debug, Deserialize)]
pub struct EnrollmentCreated {
    #[allow(dead_code)]
    pub enrollment_id: String,
    pub user_code: String,
    pub device_code: String,
    pub verification_uri: String,
    pub expires_at: String,
    pub poll_interval_seconds: u64,
}

#[derive(Clone, Deserialize)]
pub struct EnrollmentToken {
    pub node_id: String,
    pub node_secret: String,
    pub server_origin: String,
}

impl fmt::Debug for EnrollmentToken {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("EnrollmentToken")
            .field("node_id", &self.node_id)
            .field("node_secret", &"[REDACTED]")
            .field("server_origin", &self.server_origin)
            .finish()
    }
}

#[derive(Debug, Deserialize)]
struct ChallengeResp {
    nonce: String,
}

#[derive(Debug, Deserialize)]
struct TokenResp {
    access_token: String,
}

#[derive(Clone)]
pub struct ClientOptions {
    pub ca_cert: Option<std::path::PathBuf>,
    pub proxy_url: Option<String>,
    pub receive_timeout: Duration,
    pub heartbeat_interval: Duration,
    pub allow_insecure_transport: bool,
    pub allow_dev_unverified_prompt: bool,
    pub max_concurrency: u32,
}

impl fmt::Debug for ClientOptions {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ClientOptions")
            .field("ca_cert", &self.ca_cert)
            .field(
                "proxy_url",
                &self.proxy_url.as_deref().map(redact_proxy_url),
            )
            .field("receive_timeout", &self.receive_timeout)
            .field("heartbeat_interval", &self.heartbeat_interval)
            .field("allow_insecure_transport", &self.allow_insecure_transport)
            .field(
                "allow_dev_unverified_prompt",
                &self.allow_dev_unverified_prompt,
            )
            .field("max_concurrency", &self.max_concurrency)
            .finish()
    }
}

impl Default for ClientOptions {
    fn default() -> Self {
        Self {
            ca_cert: None,
            proxy_url: None,
            receive_timeout: Duration::from_secs(45),
            heartbeat_interval: Duration::from_secs(15),
            allow_insecure_transport: false,
            allow_dev_unverified_prompt: false,
            max_concurrency: 1,
        }
    }
}

pub fn compute_proof(node_secret: &str, node_id: &str, nonce: &str) -> Result<String> {
    let msg = format!("cordova-node-auth-v1\n{}\n{}", node_id, nonce);
    let mut mac = HmacSha256::new_from_slice(node_secret.as_bytes())?;
    mac.update(msg.as_bytes());
    Ok(hex::encode(mac.finalize().into_bytes()))
}

fn parse_lease_duration(deadline_str: Option<&str>, sent_str: Option<&str>) -> Option<Duration> {
    let Some(dl_s) = deadline_str else {
        return Some(Duration::from_secs(120));
    };
    let Ok(dl) = chrono::DateTime::parse_from_rfc3339(dl_s) else {
        return Some(Duration::from_secs(120));
    };
    let origin = sent_str
        .and_then(|s| chrono::DateTime::parse_from_rfc3339(s).ok())
        .map(|d| d.with_timezone(&Utc))
        .unwrap_or_else(Utc::now);
    let delta = dl.with_timezone(&Utc).signed_duration_since(origin);
    if delta <= chrono::Duration::zero() {
        return None;
    }
    Some(delta.to_std().unwrap_or_else(|_| Duration::from_secs(120)))
}

pub async fn start_enrollment(
    client: &Client,
    server: &str,
    hwid_hash: &str,
    device_name: &str,
) -> Result<EnrollmentCreated> {
    #[derive(Serialize)]
    struct Req<'a> {
        hwid_hash: &'a str,
        node_version: &'a str,
        device_name: &'a str,
    }
    let url = format!("{}/api/node/enrollments", server.trim_end_matches('/'));
    let resp = client
        .post(&url)
        .json(&Req {
            hwid_hash,
            node_version: env!("CARGO_PKG_VERSION"),
            device_name,
        })
        .send()
        .await
        .context("enrollment request failed")?;
    if !resp.status().is_success() {
        bail!("enrollment failed with status {}", resp.status());
    }
    Ok(resp.json().await?)
}

pub async fn poll_enrollment_token(
    client: &Client,
    server: &str,
    device_code: &str,
    interval_secs: u64,
) -> Result<EnrollmentToken> {
    poll_enrollment_token_until(client, server, device_code, interval_secs, None).await
}

pub async fn poll_enrollment_token_until(
    client: &Client,
    server: &str,
    device_code: &str,
    interval_secs: u64,
    expires_at: Option<&str>,
) -> Result<EnrollmentToken> {
    #[derive(Serialize)]
    struct Req<'a> {
        device_code: &'a str,
    }
    let url = format!(
        "{}/api/node/enrollments/token",
        server.trim_end_matches('/')
    );
    let interval = Duration::from_secs(interval_secs.clamp(1, MAX_RETRY_AFTER_SECS));
    let deadline = expires_at
        .and_then(|s| chrono::DateTime::parse_from_rfc3339(s).ok())
        .map(|d| d.with_timezone(&Utc));
    loop {
        if let Some(dl) = deadline {
            if Utc::now() >= dl {
                bail!("enrollment device code expired before operator approval");
            }
        }
        let resp = client.post(&url).json(&Req { device_code }).send().await?;
        if resp.status().as_u16() == 428 {
            tokio::time::sleep(interval).await;
            continue;
        }
        if resp.status().as_u16() == 503 || resp.status().as_u16() == 429 {
            let retry_after = resp
                .headers()
                .get("Retry-After")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.trim().parse::<u64>().ok())
                .unwrap_or(interval.as_secs())
                .clamp(interval.as_secs(), MAX_RETRY_AFTER_SECS);
            tokio::time::sleep(Duration::from_secs(retry_after)).await;
            continue;
        }
        if resp.status().is_success() {
            return Ok(resp.json().await?);
        }
        bail!("enrollment polling failed: status {}", resp.status());
    }
}

pub async fn fetch_ws_access_token(
    client: &Client,
    server: &str,
    node_id: &str,
    node_secret: &str,
) -> Result<String> {
    let base = server.trim_end_matches('/');
    let chal_resp = client
        .post(format!("{}/api/node/auth/challenge", base))
        .json(&serde_json::json!({ "node_id": node_id }))
        .send()
        .await?;
    if chal_resp.status().as_u16() == 503 || chal_resp.status().as_u16() == 429 {
        let secs = chal_resp
            .headers()
            .get("Retry-After")
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s.trim().parse::<u64>().ok())
            .unwrap_or(2)
            .clamp(1, MAX_RETRY_AFTER_SECS);
        return Err(RetryAfterError {
            delay: Duration::from_secs(secs),
            msg: format!("challenge deferred ({})", chal_resp.status()),
        }
        .into());
    }
    if !chal_resp.status().is_success() {
        bail!("challenge failed: {}", chal_resp.status());
    }
    let chal: ChallengeResp = chal_resp.json().await?;
    let proof = compute_proof(node_secret, node_id, &chal.nonce)?;
    let tok_resp = client
        .post(format!("{}/api/node/auth/token", base))
        .json(&serde_json::json!({
            "node_id": node_id,
            "nonce": chal.nonce,
            "proof": proof,
        }))
        .send()
        .await?;
    if tok_resp.status().as_u16() == 503 || tok_resp.status().as_u16() == 429 {
        let secs = tok_resp
            .headers()
            .get("Retry-After")
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s.trim().parse::<u64>().ok())
            .unwrap_or(2)
            .clamp(1, MAX_RETRY_AFTER_SECS);
        return Err(RetryAfterError {
            delay: Duration::from_secs(secs),
            msg: format!("auth token deferred ({})", tok_resp.status()),
        }
        .into());
    }
    if !tok_resp.status().is_success() {
        bail!("auth token failed: {}", tok_resp.status());
    }
    let tok: TokenResp = tok_resp.json().await?;
    Ok(tok.access_token)
}

pub fn local_hardware() -> Hardware {
    probe_hardware()
}

pub fn effective_ca_cert_path(explicit: Option<&Path>) -> Option<std::path::PathBuf> {
    cordova_node_proxy::effective_ca_cert_path(explicit)
}

pub async fn run_node_loop<B: InferenceBackend + 'static>(
    cfg: NodeConfig,
    backend: Arc<B>,
    shutdown: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    run_node_loop_with_options(cfg, backend, None, ClientOptions::default(), shutdown).await
}

pub async fn run_node_loop_with_ca<B: InferenceBackend + 'static>(
    cfg: NodeConfig,
    backend: Arc<B>,
    ca_cert: Option<std::path::PathBuf>,
    shutdown: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let opts = ClientOptions {
        ca_cert,
        ..Default::default()
    };
    run_node_loop_with_options(cfg, backend, None, opts, shutdown).await
}

pub async fn run_node_loop_with_options<B: InferenceBackend + 'static>(
    cfg: NodeConfig,
    backend: Arc<B>,
    model_mgr: Option<Arc<ModelManager>>,
    opts: ClientOptions,
    mut shutdown: tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let http = build_http_client(opts.ca_cert.as_deref(), opts.proxy_url.as_deref())?;
    let mut attempt: u32 = 0;

    loop {
        if *shutdown.borrow() {
            backend.shutdown().await;
            return Ok(());
        }
        let session_started = Instant::now();
        let res = run_one_session_with_options(
            &http,
            &cfg,
            backend.clone(),
            model_mgr.clone(),
            &opts,
            &mut shutdown,
        )
        .await;
        if *shutdown.borrow() {
            backend.shutdown().await;
            return Ok(());
        }
        if session_started.elapsed() >= Duration::from_secs(60) {
            attempt = 0;
        }
        let mut retry_delay: Option<Duration> = None;
        match res {
            Ok(()) => attempt = 0,
            Err(e) => {
                if let Some(ra) = e.downcast_ref::<RetryAfterError>() {
                    retry_delay = Some(ra.delay);
                }
                eprintln!(
                    "ws session ended: {}",
                    sanitize_error_message(&format!("{e:#}"))
                );
                attempt = attempt.saturating_add(1);
            }
        }
        let sleep_dur = if let Some(ra) = retry_delay {
            ra
        } else {
            let max_ms = (1000u64.saturating_mul(1u64 << attempt.min(6))).min(60_000);
            let jitter = rand::thread_rng().gen_range(0..=max_ms);
            Duration::from_millis(jitter)
        };
        tokio::select! {
            _ = tokio::time::sleep(sleep_dur) => {}
            _ = shutdown.changed() => {
                if *shutdown.borrow() {
                    backend.shutdown().await;
                    return Ok(());
                }
            }
        }
    }
}

struct QueuedFrame {
    msg_type: String,
    request_id: Option<String>,
    payload: Value,
    error: Option<EnvelopeError>,
    bytes: usize,
}

#[derive(Default)]
struct QueueInner {
    items: VecDeque<QueuedFrame>,
    total_bytes: usize,
    closed: bool,
}

#[derive(Clone)]
struct OutboundQueue {
    inner: Arc<Mutex<QueueInner>>,
    notify: Arc<Notify>,
}

impl OutboundQueue {
    fn new() -> Self {
        Self {
            inner: Arc::new(Mutex::new(QueueInner::default())),
            notify: Arc::new(Notify::new()),
        }
    }

    async fn send(
        &self,
        msg_type: String,
        request_id: Option<String>,
        payload: Value,
        error: Option<EnvelopeError>,
    ) -> Result<()> {
        let bytes = serde_json::to_vec(&payload)
            .map(|v| v.len())
            .unwrap_or(1024)
            .saturating_add(256);
        loop {
            {
                let mut g = self.inner.lock().await;
                if g.closed {
                    bail!("outbound queue closed");
                }
                if g.items.len() < OUTGOING_QUEUE_MAX_FRAMES
                    && g.total_bytes.saturating_add(bytes) <= OUTGOING_QUEUE_MAX_BYTES
                {
                    g.total_bytes = g.total_bytes.saturating_add(bytes);
                    g.items.push_back(QueuedFrame {
                        msg_type,
                        request_id,
                        payload,
                        error,
                        bytes,
                    });
                    self.notify.notify_waiters();
                    return Ok(());
                }
            }
            self.notify.notified().await;
        }
    }

    async fn try_send(
        &self,
        msg_type: String,
        request_id: Option<String>,
        payload: Value,
        error: Option<EnvelopeError>,
    ) -> bool {
        let bytes = serde_json::to_vec(&payload)
            .map(|v| v.len())
            .unwrap_or(1024)
            .saturating_add(256);
        let mut g = self.inner.lock().await;
        if g.closed
            || g.items.len() >= OUTGOING_QUEUE_MAX_FRAMES
            || g.total_bytes.saturating_add(bytes) > OUTGOING_QUEUE_MAX_BYTES
        {
            return false;
        }
        g.total_bytes = g.total_bytes.saturating_add(bytes);
        g.items.push_back(QueuedFrame {
            msg_type,
            request_id,
            payload,
            error,
            bytes,
        });
        self.notify.notify_waiters();
        true
    }

    async fn pop(&self) -> Option<QueuedFrame> {
        loop {
            let notified = self.notify.notified();
            {
                let mut g = self.inner.lock().await;
                if let Some(item) = g.items.pop_front() {
                    g.total_bytes = g.total_bytes.saturating_sub(item.bytes);
                    self.notify.notify_waiters();
                    return Some(item);
                }
                if g.closed {
                    return None;
                }
            }
            notified.await;
        }
    }

    async fn close(&self) {
        let mut g = self.inner.lock().await;
        g.closed = true;
        self.notify.notify_waiters();
    }

    #[cfg(test)]
    async fn try_pop_for_test(&self) -> Option<QueuedFrame> {
        let mut g = self.inner.lock().await;
        if let Some(item) = g.items.pop_front() {
            g.total_bytes = g.total_bytes.saturating_sub(item.bytes);
            Some(item)
        } else {
            None
        }
    }
}

struct ActiveTask {
    cancel_tx: tokio::sync::watch::Sender<bool>,
    handle: tokio::task::JoinHandle<()>,
    leases: Vec<String>,
}

struct LeaseReleaseGuard {
    model_mgr: Option<Arc<ModelManager>>,
    model_id: String,
    leases: Vec<String>,
}

impl Drop for LeaseReleaseGuard {
    fn drop(&mut self) {
        let Some(mgr) = self.model_mgr.take() else {
            return;
        };
        let model_id = std::mem::take(&mut self.model_id);
        let leases = std::mem::take(&mut self.leases);
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            handle.spawn(async move {
                for l in leases {
                    mgr.release_lease(&model_id, &l).await;
                }
            });
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn send_c3_error(
    out_tx: &OutboundQueue,
    request_id: Option<String>,
    op_type: &str,
    attempt_id: Option<String>,
    lease_id: Option<String>,
    command_id: Option<String>,
    code: &str,
    message: &str,
    retryable: bool,
) {
    let _ = out_tx
        .send(
            "error".to_string(),
            request_id,
            serde_json::json!({
                "operation_type": op_type,
                "attempt_id": attempt_id,
                "lease_id": lease_id,
                "command_id": command_id,
            }),
            Some(EnvelopeError {
                code: code.to_string(),
                message: sanitize_error_message(message),
                retryable,
            }),
        )
        .await;
}

async fn cancel_all_tasks(
    tasks_map: &Arc<Mutex<HashMap<String, ActiveTask>>>,
) -> Vec<tokio::task::JoinHandle<()>> {
    let mut handles = Vec::new();
    let mut g = tasks_map.lock().await;
    for (_, task) in g.drain() {
        let _ = task.cancel_tx.send(true);
        handles.push(task.handle);
    }
    handles
}

async fn drain_or_cancel_tasks(
    tasks_map: &Arc<Mutex<HashMap<String, ActiveTask>>>,
    max_wait: Duration,
) {
    let deadline = Instant::now() + max_wait;
    loop {
        let empty = {
            let mut g = tasks_map.lock().await;
            g.retain(|_, t| !t.handle.is_finished());
            g.is_empty()
        };
        if empty || Instant::now() >= deadline {
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    let handles = cancel_all_tasks(tasks_map).await;
    for h in handles {
        let _ = tokio::time::timeout(Duration::from_secs(5), h).await;
    }
}

fn compute_session_deadline(connection_expires_at: &str) -> tokio::time::Instant {
    let max_dl = tokio::time::Instant::now() + MAX_WS_LIFETIME;
    let Ok(dt) = chrono::DateTime::parse_from_rfc3339(connection_expires_at) else {
        return max_dl;
    };
    let delta = dt.with_timezone(&Utc).signed_duration_since(Utc::now());
    if delta <= chrono::Duration::zero() {
        return tokio::time::Instant::now();
    }
    let dur = delta
        .to_std()
        .unwrap_or(MAX_WS_LIFETIME)
        .min(MAX_WS_LIFETIME);
    tokio::time::Instant::now() + dur
}

pub async fn run_one_session<B: InferenceBackend + 'static>(
    http: &Client,
    cfg: &NodeConfig,
    backend: Arc<B>,
    shutdown: &mut tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    run_one_session_with_options(
        http,
        cfg,
        backend,
        None,
        &ClientOptions::default(),
        shutdown,
    )
    .await
}

pub async fn run_one_session_with_options<B: InferenceBackend + 'static>(
    http: &Client,
    cfg: &NodeConfig,
    backend: Arc<B>,
    model_mgr: Option<Arc<ModelManager>>,
    opts: &ClientOptions,
    shutdown: &mut tokio::sync::watch::Receiver<bool>,
) -> Result<()> {
    let jwt =
        fetch_ws_access_token(http, &cfg.server_origin, &cfg.node_id, &cfg.node_secret).await?;
    let ws_base = cfg
        .server_origin
        .trim_end_matches('/')
        .replacen("https://", "wss://", 1)
        .replacen("http://", "ws://", 1);
    let ws_url = format!("{}/api/node/ws", ws_base);

    let ws_stream = connect_ws_stream_with_options(
        &ws_url,
        &jwt,
        opts.ca_cert.as_deref(),
        opts.proxy_url.as_deref(),
        opts.allow_insecure_transport,
    )
    .await?;
    let (mut sink, mut stream) = ws_stream.split();

    let hw = local_hardware();
    let hwid = compute_hwid_hash(&cfg.install_salt, &hw);

    let hello = Envelope {
        v: 1,
        msg_type: "hello".to_string(),
        message_id: Uuid::new_v4().to_string(),
        request_id: None,
        session_id: None,
        seq: 1,
        sent_at: Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "node_id": cfg.node_id,
            "node_version": env!("CARGO_PKG_VERSION"),
            "protocol_versions": [1],
            "hardware": hw,
            "hwid_hash": hwid,
        }),
        error: None,
    };
    sink.send(Message::Text(serde_json::to_string(&hello)?))
        .await?;

    // Wait up to 5s for welcome
    let welcome_msg = tokio::time::timeout(Duration::from_secs(5), stream.next()).await?;
    let welcome_text = match welcome_msg {
        Some(Ok(Message::Text(t))) => t,
        Some(Ok(Message::Binary(_))) => bail!("binary frames forbidden by C3"),
        other => bail!("expected welcome text frame, got {:?}", other),
    };
    let welcome = parse_and_validate_frame(&welcome_text, None, 0)?;
    if welcome.msg_type != "welcome" {
        bail!("expected welcome, got {}", welcome.msg_type);
    }
    let wp: WelcomePayload = decode_payload(&welcome.payload).context("invalid welcome payload")?;
    if welcome.session_id.as_deref() != Some(wp.session_id.as_str()) || wp.session_id.is_empty() {
        bail!("welcome envelope and payload session_id mismatch");
    }
    let session_id = wp.session_id.clone();
    let mut active_catalog_version = wp.catalog_version.clone();
    let mut in_seq = welcome.seq;
    let hb_dur = Duration::from_millis(wp.heartbeat_interval_ms.clamp(1000, 60_000))
        .min(opts.heartbeat_interval.max(Duration::from_secs(1)));
    let session_deadline = compute_session_deadline(&wp.connection_expires_at);
    let session_sleep = tokio::time::sleep_until(session_deadline);
    tokio::pin!(session_sleep);

    println!(
        "Connected to coordinator (node_id={}, session_id={})",
        cfg.node_id, session_id
    );

    let out_tx = OutboundQueue::new();
    let active_tasks: Arc<Mutex<HashMap<String, ActiveTask>>> =
        Arc::new(Mutex::new(HashMap::new()));
    let draining = Arc::new(AtomicBool::new(false));
    let seen_terminal_attempts =
        Arc::new(Mutex::new(BoundedSeenSet::new(MAX_SEEN_TERMINAL_ATTEMPTS)));

    let sid_clone = session_id.clone();
    let out_rx_q = out_tx.clone();
    let writer = tokio::spawn(async move {
        let mut seq: u32 = 1; // hello was seq=1
        while let Some(item) = out_rx_q.pop().await {
            let Some(next_seq) = seq.checked_add(1) else {
                break;
            };
            seq = next_seq;
            let env = Envelope {
                v: 1,
                msg_type: item.msg_type,
                message_id: Uuid::new_v4().to_string(),
                request_id: item.request_id,
                session_id: Some(sid_clone.clone()),
                seq,
                sent_at: Utc::now().to_rfc3339(),
                payload: item.payload,
                error: item.error,
            };
            if let Ok(txt) = serde_json::to_string(&env) {
                if sink.send(Message::Text(txt)).await.is_err() {
                    break;
                }
            }
        }
        let _ = sink.close().await;
    });

    let mut hb = tokio::time::interval(hb_dur);
    hb.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut session_err: Option<anyhow::Error> = None;

    loop {
        tokio::select! {
            _ = &mut session_sleep => {
                draining.store(true, Ordering::SeqCst);
                let handles = cancel_all_tasks(&active_tasks).await;
                for h in handles {
                    let _ = tokio::time::timeout(Duration::from_secs(5), h).await;
                }
                let _ = out_tx.send("goodbye".to_string(), None, serde_json::json!({
                    "reason": "upgrade",
                    "active_leases": Vec::<String>::new(),
                }), None).await;
                break;
            }
            _ = shutdown.changed() => {
                if *shutdown.borrow() {
                    draining.store(true, Ordering::SeqCst);
                    drain_or_cancel_tasks(&active_tasks, GRACEFUL_DRAIN_TIMEOUT).await;
                    let leases: Vec<String> = {
                        let map = active_tasks.lock().await;
                        map.values().flat_map(|t| t.leases.clone()).collect()
                    };
                    let _ = out_tx.send("goodbye".to_string(), None, serde_json::json!({
                        "reason": "shutdown",
                        "active_leases": leases,
                    }), None).await;
                    break;
                }
            }
            _ = hb.tick() => {
                let leases: Vec<String> = {
                    let mut map = active_tasks.lock().await;
                    map.retain(|_, t| !t.handle.is_finished());
                    map.values().flat_map(|t| t.leases.clone()).collect()
                };
                let mut models = backend.models();
                if let Some(mgr) = &model_mgr {
                    let managed = mgr.list_node_models().await;
                    for mm in managed {
                        if let Some(existing) = models.iter_mut().find(|m| m.model_id == mm.model_id) {
                            *existing = mm;
                        } else {
                            models.push(mm);
                        }
                    }
                }
                let _ = out_tx.try_send("heartbeat".to_string(), None, serde_json::json!({
                    "active_leases": leases,
                    "hardware": local_hardware(),
                    "models": models,
                }), None).await;
            }
            frame_res = tokio::time::timeout(opts.receive_timeout, stream.next()) => {
                let frame = match frame_res {
                    Ok(f) => f,
                    Err(_) => {
                        session_err = Some(anyhow::anyhow!("websocket receive timeout ({:?})", opts.receive_timeout));
                        break;
                    }
                };
                let msg = match frame {
                    Some(Ok(Message::Text(t))) => t,
                    Some(Ok(Message::Binary(_))) => {
                        send_c3_error(&out_tx, None, "transport", None, None, None, "invalid_message", "binary frames forbidden", false).await;
                        session_err = Some(anyhow::anyhow!("binary frames forbidden by C3"));
                        break;
                    }
                    Some(Ok(Message::Ping(_))) | Some(Ok(Message::Pong(_))) | Some(Ok(Message::Frame(_))) => continue,
                    Some(Ok(Message::Close(_))) | None => break,
                    Some(Err(tokio_tungstenite::tungstenite::Error::Protocol(
                        tokio_tungstenite::tungstenite::error::ProtocolError::ResetWithoutClosingHandshake,
                    ))) if draining.load(Ordering::SeqCst) => break,
                    Some(Err(e)) => {
                        session_err = Some(e.into());
                        break;
                    }
                };

                let env = match parse_and_validate_frame(&msg, Some(&session_id), in_seq) {
                    Ok(e) => e,
                    Err(e) => {
                        send_c3_error(&out_tx, None, "transport", None, None, None, "invalid_message", &e.to_string(), false).await;
                        session_err = Some(e.into());
                        break;
                    }
                };
                in_seq = env.seq;

                match env.msg_type.as_str() {
                    "heartbeat.ack" => {}
                    "catalog.snapshot" => {
                        let snap: CatalogSnapshotPayload = match decode_payload(&env.payload) {
                            Ok(s) => s,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), "catalog.snapshot", None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        if let Some(mgr) = &model_mgr {
                            if let Err(e) = mgr.apply_catalog_snapshot(&snap.version, snap.models).await {
                                send_c3_error(&out_tx, env.request_id.clone(), "catalog.snapshot", None, None, None, "catalog_mismatch", &e.to_string(), false).await;
                                continue;
                            }
                        }
                        active_catalog_version = snap.version;
                    }
                    "model.query" => {
                        let q: ModelRefPayload = match decode_payload(&env.payload) {
                            Ok(q) => q,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), "model.query", None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        let state = if let Some(mgr) = &model_mgr {
                            serde_json::to_value(mgr.query_model_state(&q.model_id).await)?
                        } else if let Some(m) = backend.models().into_iter().find(|x| x.model_id == q.model_id) {
                            serde_json::json!({
                                "model_id": q.model_id,
                                "state": match m.state {
                                    NodeModelState::Loaded => "loaded",
                                    NodeModelState::OnDisk => "on_disk",
                                    _ => "absent",
                                },
                                "artifact_sha256": Value::Null,
                                "active_slots": m.active_slots,
                                "max_slots": m.max_slots,
                                "reason_code": Value::Null,
                            })
                        } else {
                            serde_json::json!({
                                "model_id": q.model_id,
                                "state": "absent",
                                "artifact_sha256": Value::Null,
                                "active_slots": 0,
                                "max_slots": 0,
                                "reason_code": Value::Null,
                            })
                        };
                        let _ = out_tx.send("model.state".to_string(), env.request_id.clone(), state, None).await;
                    }
                    "model.download" | "model.load" => {
                        let op_type = env.msg_type.clone();
                        let op_name = if op_type == "model.load" { "load" } else { "download" };
                        let cmd: ModelCommandPayload = match decode_payload(&env.payload) {
                            Ok(c) => c,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), &op_type, None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        if let Some(mgr) = &model_mgr {
                            let (manifest, accepted) = match mgr
                                .validate_and_begin_command(&cmd.model_id, &cmd.catalog_version, &cmd.command_id, op_name)
                                .await
                            {
                                Ok(v) => v,
                                Err(rej) => {
                                    let _ = out_tx.send("model.reject".to_string(), env.request_id.clone(), serde_json::to_value(rej)?, None).await;
                                    continue;
                                }
                            };
                            let _ = out_tx.send("model.accepted".to_string(), env.request_id.clone(), serde_json::to_value(accepted)?, None).await;
                            let out = out_tx.clone();
                            let mgr = mgr.clone();
                            let bk = backend.clone();
                            let req_id = env.request_id.clone();
                            let task_key = format!("model:{}", cmd.command_id);
                            let (ct, _crx) = tokio::sync::watch::channel(false);
                            let is_load_only = op_name == "load";
                            let max_slots_cap = opts.max_concurrency.max(1);
                            let handle = tokio::spawn(async move {
                                let out_p = out.clone();
                                let req_p = req_id.clone();
                                let _ = manifest; // already stored inside mgr state
                                if !is_load_only {
                                    if let Err(rej) = mgr
                                        .handle_model_download_after_accept(&cmd.model_id, &cmd.catalog_version, &cmd.command_id, |prog| {
                                            let out_c = out_p.clone();
                                            let req_c = req_p.clone();
                                            let val = serde_json::to_value(prog).unwrap_or_default();
                                            tokio::spawn(async move {
                                                let _ = out_c.try_send("model.progress".to_string(), req_c, val, None).await;
                                            });
                                        })
                                        .await
                                    {
                                        let _ = out.send("model.reject".to_string(), req_id, serde_json::to_value(rej).unwrap_or_default(), None).await;
                                        return;
                                    }
                                }
                                let bk_match = bk.models().into_iter().find(|m| m.model_id == cmd.model_id && matches!(m.state, NodeModelState::Loaded) && !bk.is_quarantined());
                                let backend_loaded = bk_match.is_some();
                                let bk_slots = bk_match.map(|m| m.max_slots).unwrap_or(max_slots_cap).max(1);
                                match mgr
                                    .handle_model_load(&cmd.model_id, &cmd.catalog_version, &cmd.command_id, backend_loaded, bk_slots, |prog| {
                                        let out_c = out_p.clone();
                                        let req_c = req_p.clone();
                                        let val = serde_json::to_value(prog).unwrap_or_default();
                                        tokio::spawn(async move {
                                            let _ = out_c.try_send("model.progress".to_string(), req_c, val, None).await;
                                        });
                                    })
                                    .await
                                {
                                    Ok(ready) => {
                                        let _ = out.send("model.ready".to_string(), req_id, serde_json::to_value(ready).unwrap_or_default(), None).await;
                                    }
                                    Err(rej) => {
                                        let _ = out.send("model.reject".to_string(), req_id, serde_json::to_value(rej).unwrap_or_default(), None).await;
                                    }
                                }
                            });
                            active_tasks.lock().await.insert(task_key, ActiveTask { cancel_tx: ct, handle, leases: vec![] });
                        } else if let Some(m) = backend.models().into_iter().find(|x| x.model_id == cmd.model_id) {
                            let _ = out_tx.send("model.accepted".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": cmd.model_id,
                                "command_id": cmd.command_id,
                                "operation": op_name,
                            }), None).await;
                            let _ = out_tx.send("model.ready".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": cmd.model_id,
                                "command_id": cmd.command_id,
                                "artifact_sha256": "0".repeat(64),
                                "tokenizer_sha256": "0".repeat(64),
                                "template_sha256": "0".repeat(64),
                                "max_slots": m.max_slots.max(1),
                                "verified_capacity_bytes": m.verified_capacity_bytes,
                            }), None).await;
                        } else {
                            let _ = out_tx.send("model.reject".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": cmd.model_id,
                                "command_id": cmd.command_id,
                                "code": "catalog_mismatch",
                                "retryable": false,
                            }), None).await;
                        }
                    }
                    "inference.start" => {
                        let mut raw_payload = env.payload.clone();
                        let dev_messages: Vec<ChatMessage> = if opts.allow_dev_unverified_prompt {
                            if let Some(obj) = raw_payload.as_object_mut() {
                                if let Some(dm) = obj.remove("dev_messages") {
                                    match serde_json::from_value::<Vec<ChatMessage>>(dm) {
                                        Ok(v) => v,
                                        Err(_) => {
                                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", None, None, None, "invalid_message", "invalid dev_messages payload", false).await;
                                            continue;
                                        }
                                    }
                                } else {
                                    Vec::new()
                                }
                            } else {
                                Vec::new()
                            }
                        } else {
                            Vec::new()
                        };

                        let start: InferenceStartPayload = match decode_payload(&raw_payload) {
                            Ok(p) => p,
                            Err(e) => {
                                let aid = env.payload.get("attempt_id").and_then(|v| v.as_str()).map(|s| s.to_string());
                                let lid = env.payload.get("lease_id").and_then(|v| v.as_str()).map(|s| s.to_string());
                                send_c3_error(&out_tx, env.request_id.clone(), "inference.start", aid, lid, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };

                        if draining.load(Ordering::SeqCst) {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "no_capacity", "node is draining", true).await;
                            continue;
                        }
                        if !is_valid_uuid_v4(&start.attempt_id) || !is_valid_uuid_v4(&start.lease_id) {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "invalid_message", "invalid UUIDv4 attempt_id or lease_id", false).await;
                            continue;
                        }
                        if !active_catalog_version.is_empty() && start.catalog_version != active_catalog_version {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "catalog_mismatch", "catalog_version mismatch", false).await;
                            continue;
                        }
                        if start.max_tokens == 0
                            || start.max_tokens > 32_768
                            || !start.parameters.temperature.is_finite()
                            || !(0.0..=2.0).contains(&start.parameters.temperature)
                            || !start.parameters.top_p.is_finite()
                            || start.parameters.top_p <= 0.0
                            || start.parameters.top_p > 1.0
                            || (!start.tokenization_verified && (!opts.allow_dev_unverified_prompt || dev_messages.is_empty()))
                            || (start.tokenization_verified && (start.input_token_ids.is_empty() || start.input_tokens as usize != start.input_token_ids.len()))
                        {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "invalid_message", "invalid inference bounds or tokenization", false).await;
                            continue;
                        }

                        let Some(dur) = parse_lease_duration(Some(start.deadline_at.as_str()), Some(env.sent_at.as_str())) else {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "timeout", "request deadline already expired", true).await;
                            continue;
                        };
                        let deadline_instant = tokio::time::Instant::now() + dur;

                        let backend_ok = !backend.is_quarantined()
                            && backend
                                .models()
                                .into_iter()
                                .any(|m| m.model_id == start.model_id && matches!(m.state, NodeModelState::Loaded));
                        if !backend_ok {
                            send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "model_not_found", "requested model not loaded", false).await;
                            continue;
                        }

                        {
                            let mut map = active_tasks.lock().await;
                            map.retain(|_, t| !t.handle.is_finished());
                            let seen = seen_terminal_attempts.lock().await;
                            if map.contains_key(&start.attempt_id) || seen.contains(&start.attempt_id) {
                                send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, "replayed_message", "duplicate attempt_id", false).await;
                                continue;
                            }
                        }

                        if let Some(mgr) = &model_mgr {
                            if let Some(bm) = backend.models().into_iter().find(|m| m.model_id == start.model_id) {
                                mgr.register_backend_model(&start.model_id, bm.max_slots).await;
                            }
                            if let Err(e) = mgr.acquire_lease(&start.model_id, &start.lease_id).await {
                                let code = if e.to_string().contains("no spare slot") { "no_capacity" } else { "model_not_found" };
                                send_c3_error(&out_tx, env.request_id.clone(), "inference.start", Some(start.attempt_id), Some(start.lease_id), None, code, &e.to_string(), code == "no_capacity").await;
                                continue;
                            }
                        }

                        let lease_guard = LeaseReleaseGuard {
                            model_mgr: model_mgr.clone(),
                            model_id: start.model_id.clone(),
                            leases: vec![start.lease_id.clone()],
                        };
                        let attempt_id = start.attempt_id.clone();
                        let lease_id = start.lease_id.clone();
                        let input_token_ids: Vec<i64> = start.input_token_ids.into_iter().map(i64::from).collect();
                        let (cancel_tx, mut cancel_rx) = tokio::sync::watch::channel(false);

                        let _ = out_tx.send("inference.accepted".to_string(), env.request_id.clone(), serde_json::json!({
                            "attempt_id": attempt_id,
                            "lease_id": lease_id,
                        }), None).await;

                        let out = out_tx.clone();
                        let bk = backend.clone();
                        let tasks_map = active_tasks.clone();
                        let seen_set = seen_terminal_attempts.clone();
                        let req_id = env.request_id.clone();
                        let attempt_key = attempt_id.clone();
                        let lease_for_map = lease_id.clone();

                        let handle = tokio::spawn(async move {
                            let _lease_guard = lease_guard;
                            let (chunk_tx, mut chunk_rx) =
                                tokio::sync::mpsc::channel::<BackendChunk>(32);
                            let gen_req = InferenceRequest {
                                model_id: start.model_id,
                                input_token_ids,
                                tokenization_verified: start.tokenization_verified,
                                dev_messages,
                                max_tokens: start.max_tokens,
                                temperature: start.parameters.temperature,
                                top_p: start.parameters.top_p,
                                stop: start.parameters.stop,
                            };
                            let (gen_cancel_tx, gen_cancel_rx) = tokio::sync::watch::channel(false);
                            let gen_fut = tokio::spawn(async move {
                                let _ = bk.generate_cancellable(gen_req, chunk_tx, gen_cancel_rx).await;
                            });

                            let mut chunk_idx: u32 = 0;
                            let mut last_idx: Option<u32> = None;
                            let mut out_bytes: usize = 0;
                            let mut predicted_tokens: Option<u32> = None;
                            let deadline_sleep = tokio::time::sleep_until(deadline_instant);
                            tokio::pin!(deadline_sleep);

                            loop {
                                tokio::select! {
                                    _ = &mut deadline_sleep => {
                                        let _ = gen_cancel_tx.send(true);
                                        let _ = gen_fut.await;
                                        send_c3_error(&out, req_id.clone(), "inference.start", Some(attempt_id.clone()), Some(lease_id.clone()), None, "timeout", "inference lease deadline exceeded", true).await;
                                        break;
                                    }
                                    _ = cancel_rx.changed() => {
                                        if *cancel_rx.borrow() {
                                            let _ = gen_cancel_tx.send(true);
                                            let _ = gen_fut.await;
                                            let _ = out.send("inference.cancelled".to_string(), req_id.clone(), serde_json::json!({
                                                "attempt_id": attempt_id,
                                                "lease_id": lease_id,
                                            }), None).await;
                                            break;
                                        }
                                    }
                                    c = chunk_rx.recv() => {
                                        match c {
                                            Some(BackendChunk::Delta(text)) => {
                                                if validate_delta_text(&text).is_err() {
                                                    let _ = gen_cancel_tx.send(true);
                                                    let _ = gen_fut.await;
                                                    send_c3_error(&out, req_id.clone(), "inference.start", Some(attempt_id.clone()), Some(lease_id.clone()), None, "output_limit", "delta exceeded 16 KiB limit", false).await;
                                                    break;
                                                }
                                                out_bytes = out_bytes.saturating_add(text.len());
                                                let _ = out.send("inference.delta".to_string(), req_id.clone(), serde_json::json!({
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "chunk_index": chunk_idx,
                                                    "text": text,
                                                }), None).await;
                                                last_idx = Some(chunk_idx);
                                                chunk_idx = chunk_idx.saturating_add(1);
                                            }
                                            Some(BackendChunk::TokenCount(toks)) => {
                                                predicted_tokens = Some(toks);
                                            }
                                            Some(BackendChunk::Done { finish_reason }) => {
                                                let _ = gen_fut.await;
                                                let claimed = predicted_tokens.unwrap_or_else(|| {
                                                    u32::try_from(out_bytes.saturating_add(3) / 4).unwrap_or(u32::MAX)
                                                });
                                                let _ = out.send("inference.complete".to_string(), req_id.clone(), serde_json::json!({
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "last_chunk_index": last_idx,
                                                    "finish_reason": finish_reason,
                                                    "claimed_input_tokens": start.input_tokens,
                                                    "claimed_output_tokens": claimed,
                                                }), None).await;
                                                break;
                                            }
                                            Some(BackendChunk::Error(e)) => {
                                                let _ = gen_fut.await;
                                                let safe_err = sanitize_error_message(&e);
                                                eprintln!("inference.error: attempt_id={} err={}", attempt_id, safe_err);
                                                // C3 contract: emit error frame with code="inference_failed", NEVER inference.complete
                                                send_c3_error(&out, req_id.clone(), "inference.start", Some(attempt_id.clone()), Some(lease_id.clone()), None, "inference_failed", &safe_err, true).await;
                                                break;
                                            }
                                            None => {
                                                let _ = gen_fut.await;
                                                send_c3_error(&out, req_id.clone(), "inference.start", Some(attempt_id.clone()), Some(lease_id.clone()), None, "inference_failed", "inference stream ended unexpectedly", true).await;
                                                break;
                                            }
                                        }
                                    }
                                }
                            }
                            seen_set.lock().await.insert(attempt_id.clone());
                            tasks_map.lock().await.remove(&attempt_id);
                        });
                        active_tasks.lock().await.insert(attempt_key, ActiveTask { cancel_tx, handle, leases: vec![lease_for_map] });
                    }
                    "inference.cancel" => {
                        let c: InferenceCancelPayload = match decode_payload(&env.payload) {
                            Ok(c) => c,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), "inference.cancel", None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        if let Some(t) = active_tasks.lock().await.get(&c.attempt_id) {
                            let _ = t.cancel_tx.send(true);
                        }
                    }
                    "benchmark.start" => {
                        let bp: BenchmarkStartPayload = match decode_payload(&env.payload) {
                            Ok(b) => b,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), "benchmark.start", None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        if !is_valid_uuid_v4(&bp.benchmark_id)
                            || bp.required_concurrency == 0
                            || bp.leases.len() != bp.required_concurrency as usize
                            || bp.leases.iter().enumerate().any(|(i, l)| l.slot_index as usize != i || !is_valid_uuid_v4(&l.lease_id))
                            || bp.input_token_ids.is_empty()
                        {
                            send_c3_error(&out_tx, env.request_id.clone(), "benchmark.start", None, None, None, "invalid_message", "invalid benchmark parameters", false).await;
                            continue;
                        }
                        if !active_catalog_version.is_empty() && bp.catalog_version != active_catalog_version {
                            send_c3_error(&out_tx, env.request_id.clone(), "benchmark.start", None, None, None, "catalog_mismatch", "catalog_version mismatch", false).await;
                            continue;
                        }
                        if draining.load(Ordering::SeqCst) {
                            send_c3_error(&out_tx, env.request_id.clone(), "benchmark.start", None, None, None, "no_capacity", "node is draining", true).await;
                            continue;
                        }
                        let mut acquired = Vec::new();
                        if let Some(mgr) = &model_mgr {
                            for bm in backend.models() {
                                if bm.model_id == bp.model_id {
                                    mgr.register_backend_model(&bm.model_id, bm.max_slots.max(bp.required_concurrency)).await;
                                }
                            }
                            let mut acquire_err = None;
                            for l in &bp.leases {
                                if let Err(e) = mgr.acquire_lease(&bp.model_id, &l.lease_id).await {
                                    acquire_err = Some(e);
                                    break;
                                }
                                acquired.push(l.lease_id.clone());
                            }
                            if let Some(e) = acquire_err {
                                for l in acquired {
                                    mgr.release_lease(&bp.model_id, &l).await;
                                }
                                let code = if e.to_string().contains("no spare slot") { "no_capacity" } else { "model_not_found" };
                                send_c3_error(&out_tx, env.request_id.clone(), "benchmark.start", None, None, None, code, &e.to_string(), code == "no_capacity").await;
                                continue;
                            }
                        } else {
                            for l in &bp.leases {
                                acquired.push(l.lease_id.clone());
                            }
                        }
                        let lease_guard = LeaseReleaseGuard {
                            model_mgr: model_mgr.clone(),
                            model_id: bp.model_id.clone(),
                            leases: acquired.clone(),
                        };
                        let task_key = format!("bench:{}", bp.benchmark_id);
                        let (cancel_tx, cancel_rx) = tokio::sync::watch::channel(false);
                        let out = out_tx.clone();
                        let bk = backend.clone();
                        let req_id = env.request_id.clone();
                        let tasks_map = active_tasks.clone();
                        let tk_clone = task_key.clone();

                        let handle = tokio::spawn(async move {
                            let _lease_guard = lease_guard;
                            let input_tokens: Vec<i64> = bp.input_token_ids.into_iter().map(i64::from).collect();
                            let mut handles = Vec::with_capacity(bp.leases.len());
                            for l in bp.leases {
                                let out_s = out.clone();
                                let bk_s = bk.clone();
                                let bid = bp.benchmark_id.clone();
                                let mid = bp.model_id.clone();
                                let toks = input_tokens.clone();
                                let rid = req_id.clone();
                                let c_rx = cancel_rx.clone();
                                handles.push(tokio::spawn(async move {
                                    let (ctx, mut crx) = tokio::sync::mpsc::channel::<BackendChunk>(32);
                                    let req = InferenceRequest {
                                        model_id: mid,
                                        input_token_ids: toks,
                                        tokenization_verified: true,
                                        dev_messages: vec![],
                                        max_tokens: bp.max_tokens,
                                        temperature: 0.0,
                                        top_p: 1.0,
                                        stop: vec![],
                                    };
                                    let gf = tokio::spawn(async move {
                                        let _ = bk_s.generate_cancellable(req, ctx, c_rx).await;
                                    });
                                    let mut idx = 0u32;
                                    let mut out_bytes: usize = 0;
                                    let mut predicted_tokens: Option<u32> = None;
                                    let mut finish = "stop".to_string();
                                    let mut ok = false;
                                    while let Some(c) = crx.recv().await {
                                        match c {
                                            BackendChunk::Delta(text) => {
                                                out_bytes = out_bytes.saturating_add(text.len());
                                                let _ = out_s.send("benchmark.delta".to_string(), rid.clone(), serde_json::json!({
                                                    "benchmark_id": bid,
                                                    "slot_index": l.slot_index,
                                                    "lease_id": l.lease_id,
                                                    "chunk_index": idx,
                                                    "text": text,
                                                }), None).await;
                                                idx = idx.saturating_add(1);
                                            }
                                            BackendChunk::TokenCount(toks) => {
                                                predicted_tokens = Some(toks);
                                            }
                                            BackendChunk::Done { finish_reason } => {
                                                finish = finish_reason;
                                                ok = true;
                                                break;
                                            }
                                            BackendChunk::Error(_) => break,
                                        }
                                    }
                                    let _ = gf.await;
                                    let claimed_tok = predicted_tokens.unwrap_or_else(|| {
                                        u32::try_from(out_bytes.saturating_add(3) / 4).unwrap_or(u32::MAX)
                                    });
                                    (ok, BenchmarkSlotResult {
                                        slot_index: l.slot_index,
                                        lease_id: l.lease_id,
                                        claimed_output_tokens: claimed_tok,
                                        finish_reason: finish,
                                    })
                                }));
                            }
                            // Slot tasks observe `cancel_rx` clones and finish their own slot cleanup;
                            // never abort them mid-erase (SEC-H2).
                            let mut slot_results = Vec::new();
                            let mut completed_slots = 0u32;
                            for h in handles {
                                if let Ok((ok, sr)) = h.await {
                                    if ok {
                                        completed_slots += 1;
                                    }
                                    slot_results.push(sr);
                                }
                            }
                            if !*cancel_rx.borrow() {
                                let hw = local_hardware();
                                let reported_peak = hw.reported_total_vram_bytes.saturating_sub(hw.reported_free_vram_bytes);
                                let _ = out.send("benchmark.result".to_string(), req_id, serde_json::json!({
                                    "benchmark_id": bp.benchmark_id,
                                    "slots": slot_results,
                                    "reported_peak_vram_bytes": reported_peak,
                                    "completed_slots": completed_slots,
                                }), None).await;
                            }
                            tasks_map.lock().await.remove(&tk_clone);
                        });
                        active_tasks.lock().await.insert(task_key, ActiveTask { cancel_tx, handle, leases: acquired });
                    }
                    "drain" => {
                        let d: DrainPayload = match decode_payload(&env.payload) {
                            Ok(d) => d,
                            Err(e) => {
                                send_c3_error(&out_tx, env.request_id.clone(), "drain", None, None, None, "invalid_message", &e.to_string(), false).await;
                                continue;
                            }
                        };
                        let _ = &d;
                        draining.store(true, Ordering::SeqCst);
                        let leases: Vec<String> = {
                            let map = active_tasks.lock().await;
                            map.values().flat_map(|t| t.leases.clone()).collect()
                        };
                        let _ = out_tx.send("drain.ack".to_string(), env.request_id.clone(), serde_json::json!({
                            "active_leases": leases,
                        }), None).await;
                    }
                    _ => {}
                }
            }
        }
    }

    let handles = cancel_all_tasks(&active_tasks).await;
    for h in handles {
        let _ = tokio::time::timeout(Duration::from_secs(5), h).await;
    }
    out_tx.close().await;
    let _ = tokio::time::timeout(Duration::from_secs(2), writer).await;
    if let Some(err) = session_err {
        return Err(err);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn outbound_queue_enforces_frame_and_byte_caps() {
        let q = OutboundQueue::new();
        for i in 0..OUTGOING_QUEUE_MAX_FRAMES {
            assert!(
                q.try_send("heartbeat".into(), None, serde_json::json!({"n": i}), None,)
                    .await,
                "frame {} should fit under {} limit",
                i,
                OUTGOING_QUEUE_MAX_FRAMES
            );
        }
        assert!(
            !q.try_send("heartbeat".into(), None, serde_json::json!({"n": 99}), None)
                .await,
            "33rd frame must be rejected by OUTGOING_QUEUE_MAX_FRAMES"
        );
        let popped = q.pop().await.expect("expected queued frame");
        assert_eq!(popped.msg_type, "heartbeat");
        assert!(
            q.try_send(
                "heartbeat".into(),
                None,
                serde_json::json!({"n": 100}),
                None
            )
            .await
        );
        while q.try_pop_for_test().await.is_some() {}

        let chunk = "a".repeat(OUTGOING_QUEUE_MAX_BYTES / 2);
        assert!(
            q.try_send(
                "inference.delta".into(),
                None,
                serde_json::json!({"text": chunk}),
                None
            )
            .await
        );
        assert!(
            !q.try_send(
                "inference.delta".into(),
                None,
                serde_json::json!({"text": chunk}),
                None
            )
            .await,
            "second half-MiB frame + overhead must be rejected by OUTGOING_QUEUE_MAX_BYTES"
        );
    }

    #[test]
    fn bounded_seen_set_evicts_oldest_and_ignores_duplicates() {
        let mut seen = BoundedSeenSet::new(3);
        assert!(seen.insert("att-1".into()));
        assert!(seen.insert("att-2".into()));
        assert!(seen.insert("att-3".into()));
        // Duplicate insert must not evict an existing entry.
        assert!(!seen.insert("att-1".into()));
        assert!(seen.contains("att-1"));
        assert!(seen.contains("att-2"));
        assert!(seen.contains("att-3"));

        // Overflow evicts oldest (att-1).
        assert!(seen.insert("att-4".into()));
        assert!(!seen.contains("att-1"));
        assert!(seen.contains("att-2"));
        assert!(seen.contains("att-3"));
        assert!(seen.contains("att-4"));

        // Re-inserting evicted entry succeeds and evicts att-2.
        assert!(seen.insert("att-1".into()));
        assert!(seen.contains("att-1"));
        assert!(!seen.contains("att-2"));
        assert!(seen.contains("att-3"));
        assert!(seen.contains("att-4"));
    }
}
