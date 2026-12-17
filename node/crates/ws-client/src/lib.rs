#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use chrono::Utc;
use cordova_node_credentials::{compute_hwid_hash, NodeConfig};
use cordova_node_hardware::probe_hardware;
use cordova_node_inference::{BackendChunk, ChatMessage, InferenceBackend, InferenceRequest};
use cordova_node_model_manager::ModelManager;
use cordova_node_protocol::{
    parse_and_validate_frame, sanitize_error_message, validate_delta_text, BenchmarkLease,
    BenchmarkSlotResult, Envelope, EnvelopeError, Hardware,
};
use cordova_node_proxy::{build_http_client, connect_ws_stream};
use futures_util::{SinkExt, StreamExt};
use hmac::{Hmac, Mac};
use rand::Rng;
use reqwest::Client;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::Sha256;
use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::sync::{mpsc, Mutex};
use tokio_tungstenite::tungstenite::Message;
use uuid::Uuid;

type HmacSha256 = Hmac<Sha256>;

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

#[derive(Debug, Deserialize)]
pub struct EnrollmentToken {
    pub node_id: String,
    pub node_secret: String,
    pub server_origin: String,
}

#[derive(Debug, Deserialize)]
struct ChallengeResp {
    nonce: String,
}

#[derive(Debug, Deserialize)]
struct TokenResp {
    access_token: String,
}

#[derive(Debug, Clone)]
pub struct ClientOptions {
    pub ca_cert: Option<std::path::PathBuf>,
    pub proxy_url: Option<String>,
    pub receive_timeout: Duration,
    pub heartbeat_interval: Duration,
}

impl Default for ClientOptions {
    fn default() -> Self {
        Self {
            ca_cert: None,
            proxy_url: None,
            receive_timeout: Duration::from_secs(45),
            heartbeat_interval: Duration::from_secs(15),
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
    #[derive(Serialize)]
    struct Req<'a> {
        device_code: &'a str,
    }
    let url = format!(
        "{}/api/node/enrollments/token",
        server.trim_end_matches('/')
    );
    let interval = Duration::from_secs(interval_secs.max(1));
    loop {
        let resp = client.post(&url).json(&Req { device_code }).send().await?;
        if resp.status().as_u16() == 428 {
            tokio::time::sleep(interval).await;
            continue;
        }
        if resp.status().as_u16() == 503 {
            let retry_after = resp
                .headers()
                .get("Retry-After")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.trim().parse::<u64>().ok())
                .unwrap_or(interval.as_secs())
                .max(1);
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
            return Ok(());
        }
        if session_started.elapsed() >= Duration::from_secs(60) {
            attempt = 0;
        }
        match res {
            Ok(()) => attempt = 0,
            Err(e) => {
                eprintln!("ws session ended: {e:#}");
                attempt = attempt.saturating_add(1);
            }
        }
        let max_ms = (1000u64.saturating_mul(1u64 << attempt.min(6))).min(60_000);
        let jitter = rand::thread_rng().gen_range(0..=max_ms);
        tokio::select! {
            _ = tokio::time::sleep(Duration::from_millis(jitter)) => {}
            _ = shutdown.changed() => {
                if *shutdown.borrow() {
                    return Ok(());
                }
            }
        }
    }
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

    let ws_stream = connect_ws_stream(
        &ws_url,
        &jwt,
        opts.ca_cert.as_deref(),
        opts.proxy_url.as_deref(),
    )
    .await?;
    let (mut sink, mut stream) = ws_stream.split();

    let hw = local_hardware();
    let hwid = compute_hwid_hash(&cfg.install_salt);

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
    let session_id = welcome
        .session_id
        .ok_or_else(|| anyhow::anyhow!("welcome missing session_id"))?;
    let mut in_seq = welcome.seq;
    println!(
        "Connected to coordinator (node_id={}, session_id={})",
        cfg.node_id, session_id
    );

    let (out_tx, mut out_rx) =
        mpsc::channel::<(String, Option<String>, Value, Option<EnvelopeError>)>(64);

    let active_tasks: Arc<Mutex<HashMap<String, tokio::sync::watch::Sender<bool>>>> =
        Arc::new(Mutex::new(HashMap::new()));
    let draining = Arc::new(std::sync::atomic::AtomicBool::new(false));

    let sid_clone = session_id.clone();
    let writer = tokio::spawn(async move {
        let mut seq: u32 = 1; // hello was seq=1
        while let Some((msg_type, req_id, payload, error)) = out_rx.recv().await {
            seq = seq.saturating_add(1);
            let env = Envelope {
                v: 1,
                msg_type,
                message_id: Uuid::new_v4().to_string(),
                request_id: req_id,
                session_id: Some(sid_clone.clone()),
                seq,
                sent_at: Utc::now().to_rfc3339(),
                payload,
                error,
            };
            if let Ok(txt) = serde_json::to_string(&env) {
                if sink.send(Message::Text(txt)).await.is_err() {
                    break;
                }
            }
        }
    });

    let mut hb = tokio::time::interval(opts.heartbeat_interval);
    hb.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);

    loop {
        tokio::select! {
            _ = shutdown.changed() => {
                if *shutdown.borrow() {
                    let leases: Vec<String> = {
                        let map = active_tasks.lock().await;
                        for tx in map.values() {
                            let _ = tx.send(true);
                        }
                        map.keys().cloned().collect()
                    };
                    let _ = out_tx.send(("goodbye".to_string(), None, serde_json::json!({
                        "reason": "shutdown",
                        "active_leases": leases,
                    }), None)).await;
                    tokio::time::sleep(Duration::from_millis(50)).await;
                    break;
                }
            }
            _ = hb.tick() => {
                let leases: Vec<String> = active_tasks.lock().await.keys().cloned().collect();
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
                let _ = out_tx.send(("heartbeat".to_string(), None, serde_json::json!({
                    "active_leases": leases,
                    "hardware": local_hardware(),
                    "models": models,
                }), None)).await;
            }
            frame_res = tokio::time::timeout(opts.receive_timeout, stream.next()) => {
                let frame = match frame_res {
                    Ok(f) => f,
                    Err(_) => {
                        writer.abort();
                        bail!("websocket receive timeout ({:?})", opts.receive_timeout);
                    }
                };
                let msg = match frame {
                    Some(Ok(Message::Text(t))) => t,
                    Some(Ok(Message::Binary(_))) => {
                        let _ = out_tx.send(("error".to_string(), None, serde_json::json!({
                            "operation_type": "transport",
                            "attempt_id": Value::Null,
                            "lease_id": Value::Null,
                            "command_id": Value::Null,
                        }), Some(EnvelopeError {
                            code: "invalid_message".to_string(),
                            message: "binary frames forbidden".to_string(),
                            retryable: false,
                        }))).await;
                        writer.abort();
                        bail!("binary frames forbidden by C3");
                    }
                    Some(Ok(Message::Ping(_))) | Some(Ok(Message::Pong(_))) | Some(Ok(Message::Frame(_))) => continue,
                    Some(Ok(Message::Close(_))) | None => break,
                    Some(Err(tokio_tungstenite::tungstenite::Error::Protocol(
                        tokio_tungstenite::tungstenite::error::ProtocolError::ResetWithoutClosingHandshake,
                    ))) if draining.load(std::sync::atomic::Ordering::SeqCst) => break,
                    Some(Err(e)) => {
                        writer.abort();
                        return Err(e.into());
                    }
                };

                let env = match parse_and_validate_frame(&msg, Some(&session_id), in_seq) {
                    Ok(e) => e,
                    Err(e) => {
                        let _ = out_tx.send(("error".to_string(), None, serde_json::json!({
                            "operation_type": "transport",
                            "attempt_id": Value::Null,
                            "lease_id": Value::Null,
                            "command_id": Value::Null,
                        }), Some(EnvelopeError {
                            code: "invalid_message".to_string(),
                            message: sanitize_error_message(&e.to_string()),
                            retryable: false,
                        }))).await;
                        writer.abort();
                        return Err(e.into());
                    }
                };
                in_seq = env.seq;

                match env.msg_type.as_str() {
                    "heartbeat.ack" => {}
                    "catalog.snapshot" => {
                        if let Some(mgr) = &model_mgr {
                            let ver = env.payload["version"].as_str().unwrap_or_default().to_string();
                            if let Ok(manifests) = serde_json::from_value(env.payload["models"].clone()) {
                                if let Err(e) = mgr.apply_catalog_snapshot(&ver, manifests).await {
                                    let _ = out_tx.send(("error".to_string(), env.request_id.clone(), serde_json::json!({
                                        "operation_type": "catalog.snapshot",
                                        "attempt_id": Value::Null,
                                        "lease_id": Value::Null,
                                        "command_id": Value::Null,
                                    }), Some(EnvelopeError {
                                        code: "catalog_mismatch".to_string(),
                                        message: sanitize_error_message(&e.to_string()),
                                        retryable: false,
                                    }))).await;
                                }
                            }
                        }
                    }
                    "model.query" => {
                        let mid = env.payload["model_id"].as_str().unwrap_or_default().to_string();
                        let state = if let Some(mgr) = &model_mgr {
                            let s = mgr.query_model_state(&mid).await;
                            if s.state == "absent" {
                                if let Some(m) = backend.models().into_iter().find(|x| x.model_id == mid) {
                                    serde_json::json!({
                                        "model_id": mid,
                                        "state": "loaded",
                                        "artifact_sha256": Value::Null,
                                        "active_slots": m.active_slots,
                                        "max_slots": m.max_slots,
                                        "reason_code": Value::Null,
                                    })
                                } else {
                                    serde_json::to_value(s)?
                                }
                            } else {
                                serde_json::to_value(s)?
                            }
                        } else if let Some(m) = backend.models().into_iter().find(|x| x.model_id == mid) {
                            serde_json::json!({
                                "model_id": mid,
                                "state": "loaded",
                                "artifact_sha256": Value::Null,
                                "active_slots": m.active_slots,
                                "max_slots": m.max_slots,
                                "reason_code": Value::Null,
                            })
                        } else {
                            serde_json::json!({
                                "model_id": mid,
                                "state": "absent",
                                "artifact_sha256": Value::Null,
                                "active_slots": 0,
                                "max_slots": 0,
                                "reason_code": Value::Null,
                            })
                        };
                        let _ = out_tx.send(("model.state".to_string(), env.request_id.clone(), state, None)).await;
                    }
                    "model.download" | "model.load" => {
                        let mid = env.payload["model_id"].as_str().unwrap_or_default().to_string();
                        let cat_ver = env.payload["catalog_version"].as_str().unwrap_or_default().to_string();
                        let cmd_id = env.payload["command_id"].as_str().unwrap_or_default().to_string();
                        if let Some(mgr) = &model_mgr {
                            let out = out_tx.clone();
                            let mgr = mgr.clone();
                            let req_id = env.request_id.clone();
                            let op_name = if env.msg_type == "model.load" { "load" } else { "download" }.to_string();
                            tokio::spawn(async move {
                                let _ = out.send(("model.accepted".to_string(), req_id.clone(), serde_json::json!({
                                    "model_id": mid,
                                    "command_id": cmd_id,
                                    "operation": op_name,
                                }), None)).await;
                                let out_p = out.clone();
                                let req_p = req_id.clone();
                                match mgr.handle_model_download(&mid, &cat_ver, &cmd_id, |prog| {
                                    let _ = out_p.try_send(("model.progress".to_string(), req_p.clone(), serde_json::to_value(prog).unwrap_or_default(), None));
                                }).await {
                                    Ok((_acc, ready)) => {
                                        let _ = out.send(("model.ready".to_string(), req_id, serde_json::to_value(ready).unwrap_or_default(), None)).await;
                                    }
                                    Err(rej) => {
                                        let _ = out.send(("model.reject".to_string(), req_id, serde_json::to_value(rej).unwrap_or_default(), None)).await;
                                    }
                                }
                            });
                        } else if let Some(m) = backend.models().into_iter().find(|x| x.model_id == mid) {
                            let _ = out_tx.send(("model.accepted".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": mid,
                                "command_id": cmd_id,
                                "operation": if env.msg_type == "model.load" { "load" } else { "download" },
                            }), None)).await;
                            let _ = out_tx.send(("model.ready".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": mid,
                                "command_id": cmd_id,
                                "artifact_sha256": "0".repeat(64),
                                "tokenizer_sha256": "0".repeat(64),
                                "template_sha256": "0".repeat(64),
                                "max_slots": m.max_slots.max(1),
                                "verified_capacity_bytes": m.verified_capacity_bytes,
                            }), None)).await;
                        } else {
                            let _ = out_tx.send(("model.reject".to_string(), env.request_id.clone(), serde_json::json!({
                                "model_id": mid,
                                "command_id": cmd_id,
                                "code": "catalog_mismatch",
                                "retryable": false,
                            }), None)).await;
                        }
                    }
                    "inference.start" => {
                        let attempt_id = env.payload["attempt_id"].as_str().unwrap_or_default().to_string();
                        let lease_id = env.payload["lease_id"].as_str().unwrap_or_default().to_string();
                        let model_id = env.payload["model_id"].as_str().unwrap_or_default().to_string();
                        let max_tokens = env.payload["max_tokens"].as_u64().unwrap_or(256) as u32;
                        let input_token_ids: Vec<i64> = env.payload["input_token_ids"]
                            .as_array()
                            .map(|a| a.iter().filter_map(|x| x.as_i64()).collect())
                            .unwrap_or_default();

                        if draining.load(std::sync::atomic::Ordering::SeqCst) {
                            let _ = out_tx.send(("error".to_string(), env.request_id.clone(), serde_json::json!({
                                "operation_type": "inference.start",
                                "attempt_id": attempt_id,
                                "lease_id": lease_id,
                                "command_id": Value::Null,
                            }), Some(EnvelopeError {
                                code: "no_capacity".to_string(),
                                message: "node is draining".to_string(),
                                retryable: true,
                            }))).await;
                            continue;
                        }

                        let deadline_instant = match parse_lease_duration(
                            env.payload.get("deadline_at").and_then(|v| v.as_str()),
                            Some(env.sent_at.as_str()),
                        ) {
                            Some(dur) => tokio::time::Instant::now() + dur,
                            None => {
                                let _ = out_tx.send(("error".to_string(), env.request_id.clone(), serde_json::json!({
                                    "operation_type": "inference.start",
                                    "attempt_id": attempt_id,
                                    "lease_id": lease_id,
                                    "command_id": Value::Null,
                                }), Some(EnvelopeError {
                                    code: "timeout".to_string(),
                                    message: "request deadline already expired".to_string(),
                                    retryable: true,
                                }))).await;
                                continue;
                            }
                        };

                        let tokenization_verified = match env
                            .payload
                            .get("tokenization_verified")
                            .and_then(|v| v.as_bool())
                        {
                            Some(v) => v,
                            None => {
                                let _ = out_tx.send((
                                    "error".to_string(),
                                    env.request_id.clone(),
                                    serde_json::json!({
                                        "operation_type": "inference.start",
                                        "attempt_id": if attempt_id.is_empty() { Value::Null } else { Value::String(attempt_id) },
                                        "lease_id": if lease_id.is_empty() { Value::Null } else { Value::String(lease_id) },
                                        "command_id": Value::Null,
                                    }),
                                    Some(EnvelopeError {
                                        code: "invalid_message".to_string(),
                                        message: "inference.start requires boolean tokenization_verified".to_string(),
                                        retryable: false,
                                    }),
                                )).await;
                                continue;
                            }
                        };

                        let temperature = env.payload["parameters"]["temperature"].as_f64().unwrap_or(0.7);
                        let top_p = env.payload["parameters"]["top_p"].as_f64().unwrap_or(1.0);
                        let stop: Vec<String> = env.payload["parameters"]["stop"]
                            .as_array()
                            .map(|a| a.iter().filter_map(|x| x.as_str().map(|s| s.to_string())).collect())
                            .unwrap_or_default();
                        let dev_messages: Vec<ChatMessage> = env
                            .payload
                            .get("dev_messages")
                            .and_then(|v| serde_json::from_value(v.clone()).ok())
                            .unwrap_or_default();
                        println!(
                            "inference.start received: attempt_id={} model={} verified={} max_tokens={} dev_msgs={}",
                            attempt_id,
                            model_id,
                            tokenization_verified,
                            max_tokens,
                            dev_messages.len()
                        );

                        let (cancel_tx, mut cancel_rx) = tokio::sync::watch::channel(false);
                        active_tasks.lock().await.insert(attempt_id.clone(), cancel_tx);

                        let out = out_tx.clone();
                        let bk = backend.clone();
                        let tasks_map = active_tasks.clone();
                        let req_id = env.request_id.clone();

                        tokio::spawn(async move {
                            let _ = out.send(("inference.accepted".to_string(), req_id.clone(), serde_json::json!({
                                "attempt_id": attempt_id,
                                "lease_id": lease_id,
                            }), None)).await;

                            let (chunk_tx, mut chunk_rx) = mpsc::channel::<BackendChunk>(32);
                            let gen_req = InferenceRequest {
                                model_id,
                                input_token_ids,
                                tokenization_verified,
                                dev_messages,
                                max_tokens,
                                temperature,
                                top_p,
                                stop,
                            };
                            let (gen_cancel_tx, gen_cancel_rx) = tokio::sync::watch::channel(false);
                            let mut gen_fut = tokio::spawn(async move {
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
                                        if tokio::time::timeout(Duration::from_secs(2), &mut gen_fut).await.is_err() {
                                            gen_fut.abort();
                                        }
                                        let _ = out.send(("error".to_string(), req_id.clone(), serde_json::json!({
                                            "operation_type": "inference.start",
                                            "attempt_id": attempt_id,
                                            "lease_id": lease_id,
                                            "command_id": Value::Null,
                                        }), Some(EnvelopeError {
                                            code: "timeout".to_string(),
                                            message: "inference lease deadline exceeded".to_string(),
                                            retryable: true,
                                        }))).await;
                                        break;
                                    }
                                    _ = cancel_rx.changed() => {
                                        if *cancel_rx.borrow() {
                                            let _ = gen_cancel_tx.send(true);
                                            if tokio::time::timeout(Duration::from_secs(2), &mut gen_fut).await.is_err() {
                                                gen_fut.abort();
                                            }
                                            let _ = out.send(("inference.cancelled".to_string(), req_id.clone(), serde_json::json!({
                                                "attempt_id": attempt_id,
                                                "lease_id": lease_id,
                                            }), None)).await;
                                            break;
                                        }
                                    }
                                    c = chunk_rx.recv() => {
                                        match c {
                                            Some(BackendChunk::Delta(text)) => {
                                                if validate_delta_text(&text).is_err() {
                                                    let _ = gen_cancel_tx.send(true);
                                                    if tokio::time::timeout(Duration::from_secs(2), &mut gen_fut).await.is_err() {
                                                        gen_fut.abort();
                                                    }
                                                    let _ = out.send(("error".to_string(), req_id.clone(), serde_json::json!({
                                                        "operation_type": "inference.start",
                                                        "attempt_id": attempt_id,
                                                        "lease_id": lease_id,
                                                        "command_id": Value::Null,
                                                    }), Some(EnvelopeError {
                                                        code: "output_limit".to_string(),
                                                        message: "delta exceeded 16 KiB limit".to_string(),
                                                        retryable: false,
                                                    }))).await;
                                                    break;
                                                }
                                                out_bytes = out_bytes.saturating_add(text.len());
                                                let _ = out.send(("inference.delta".to_string(), req_id.clone(), serde_json::json!({
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "chunk_index": chunk_idx,
                                                    "text": text,
                                                }), None)).await;
                                                last_idx = Some(chunk_idx);
                                                chunk_idx += 1;
                                            }
                                            Some(BackendChunk::TokenCount(toks)) => {
                                                predicted_tokens = Some(toks);
                                            }
                                            Some(BackendChunk::Done { finish_reason }) => {
                                                let claimed = predicted_tokens.unwrap_or_else(|| {
                                                    u32::try_from(out_bytes.saturating_add(3) / 4).unwrap_or(u32::MAX)
                                                });
                                                println!(
                                                    "inference.complete: attempt_id={} finish_reason={} claimed_tokens={}",
                                                    attempt_id, finish_reason, claimed
                                                );
                                                let _ = out.send(("inference.complete".to_string(), req_id.clone(), serde_json::json!({
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "last_chunk_index": last_idx,
                                                    "finish_reason": finish_reason,
                                                    "claimed_input_tokens": 0,
                                                    "claimed_output_tokens": claimed,
                                                }), None)).await;
                                                break;
                                            }
                                            Some(BackendChunk::Error(e)) => {
                                                eprintln!("inference.error: attempt_id={} err={}", attempt_id, e);
                                                // C3 contract: emit error frame with code="inference_failed", NEVER inference.complete
                                                let _ = out.send(("error".to_string(), req_id.clone(), serde_json::json!({
                                                    "operation_type": "inference.start",
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "command_id": Value::Null,
                                                }), Some(EnvelopeError {
                                                    code: "inference_failed".to_string(),
                                                    message: sanitize_error_message(&e),
                                                    retryable: true,
                                                }))).await;
                                                break;
                                            }
                                            None => {
                                                let _ = out.send(("error".to_string(), req_id.clone(), serde_json::json!({
                                                    "operation_type": "inference.start",
                                                    "attempt_id": attempt_id,
                                                    "lease_id": lease_id,
                                                    "command_id": Value::Null,
                                                }), Some(EnvelopeError {
                                                    code: "inference_failed".to_string(),
                                                    message: "inference stream ended unexpectedly".to_string(),
                                                    retryable: true,
                                                }))).await;
                                                break;
                                            }
                                        }
                                    }
                                }
                            }
                            tasks_map.lock().await.remove(&attempt_id);
                        });
                    }
                    "inference.cancel" => {
                        let attempt_id = env.payload["attempt_id"].as_str().unwrap_or_default().to_string();
                        if let Some(tx) = active_tasks.lock().await.get(&attempt_id) {
                            let _ = tx.send(true);
                        }
                    }
                    "benchmark.start" => {
                        let benchmark_id = env.payload["benchmark_id"].as_str().unwrap_or_default().to_string();
                        let model_id = env.payload["model_id"].as_str().unwrap_or_default().to_string();
                        let max_tokens = env.payload["max_tokens"].as_u64().unwrap_or(256) as u32;
                        let input_token_ids: Vec<i64> = env.payload["input_token_ids"]
                            .as_array()
                            .map(|a| a.iter().filter_map(|x| x.as_i64()).collect())
                            .unwrap_or_default();
                        let leases: Vec<BenchmarkLease> = serde_json::from_value(env.payload["leases"].clone()).unwrap_or_default();
                        let out = out_tx.clone();
                        let bk = backend.clone();
                        let req_id = env.request_id.clone();

                        tokio::spawn(async move {
                            let mut handles = Vec::with_capacity(leases.len());
                            for l in leases {
                                let out_s = out.clone();
                                let bk_s = bk.clone();
                                let bid = benchmark_id.clone();
                                let mid = model_id.clone();
                                let toks = input_token_ids.clone();
                                let rid = req_id.clone();
                                handles.push(tokio::spawn(async move {
                                    let (ctx, mut crx) = mpsc::channel::<BackendChunk>(32);
                                    let req = InferenceRequest {
                                        model_id: mid,
                                        input_token_ids: toks,
                                        tokenization_verified: true,
                                        dev_messages: vec![],
                                        max_tokens,
                                        temperature: 0.0,
                                        top_p: 1.0,
                                        stop: vec![],
                                    };
                                    tokio::spawn(async move {
                                        let _ = bk_s.generate(req, ctx).await;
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
                                                let _ = out_s.send(("benchmark.delta".to_string(), rid.clone(), serde_json::json!({
                                                    "benchmark_id": bid,
                                                    "slot_index": l.slot_index,
                                                    "lease_id": l.lease_id,
                                                    "chunk_index": idx,
                                                    "text": text,
                                                }), None)).await;
                                                idx += 1;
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
                            let hw = local_hardware();
                            let reported_peak = hw.reported_total_vram_bytes.saturating_sub(hw.reported_free_vram_bytes);
                            let _ = out.send(("benchmark.result".to_string(), req_id, serde_json::json!({
                                "benchmark_id": benchmark_id,
                                "slots": slot_results,
                                "reported_peak_vram_bytes": reported_peak,
                                "completed_slots": completed_slots,
                            }), None)).await;
                        });
                    }
                    "drain" => {
                        draining.store(true, std::sync::atomic::Ordering::SeqCst);
                        let leases: Vec<String> = active_tasks.lock().await.keys().cloned().collect();
                        let _ = out_tx.send(("drain.ack".to_string(), env.request_id.clone(), serde_json::json!({
                            "active_leases": leases,
                        }), None)).await;
                    }
                    _ => {}
                }
            }
        }
    }

    writer.abort();
    Ok(())
}
