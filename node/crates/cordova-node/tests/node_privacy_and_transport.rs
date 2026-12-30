#![forbid(unsafe_code)]

use cordova_node::backend::{BackendChunk, InferenceBackend, InferenceRequest};
use cordova_node::config::{save_config_with_keyring, NodeConfig};
use cordova_node::ws::{run_one_session_with_options, ClientOptions, Envelope};
use cordova_node_model_manager::{DownloadPolicy, ModelManager, ModelRecord};
use futures_util::{SinkExt, StreamExt};
use std::collections::HashSet;
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;
use tokio::sync::mpsc;
use tokio_tungstenite::tungstenite::Message;

const SENTINEL: &str = "NODE_PRIVACY_SENTINEL_Δ_Я_🔑_8c4e1a9d";

struct SentinelBackend {
    mode: &'static str,
}

impl InferenceBackend for SentinelBackend {
    fn models(&self) -> Vec<cordova_contracts::NodeModel> {
        vec![cordova_contracts::NodeModel {
            model_id: "cordova-chat-small-v1".into(),
            state: cordova_contracts::NodeModelState::Loaded,
            active_slots: 0,
            max_slots: 2,
            verified_capacity_bytes: 0,
            updated_at: chrono::Utc::now().to_rfc3339(),
        }]
    }

    async fn generate(
        &self,
        _req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
    ) -> anyhow::Result<()> {
        match self.mode {
            "error" => {
                let _ = tx
                    .send(BackendChunk::Delta(format!("prefix {}", SENTINEL)))
                    .await;
                let _ = tx
                    .send(BackendChunk::Error("native slot failure".into()))
                    .await;
            }
            "slow" => {
                let _ = tx
                    .send(BackendChunk::Delta(format!("partial {}", SENTINEL)))
                    .await;
                tokio::time::sleep(Duration::from_secs(5)).await;
            }
            _ => {
                let _ = tx
                    .send(BackendChunk::Delta(format!("ok {}", SENTINEL)))
                    .await;
                let _ = tx
                    .send(BackendChunk::Done {
                        finish_reason: "stop".into(),
                    })
                    .await;
            }
        }
        Ok(())
    }
}

async fn spawn_mock_node_control_server(
    frames_to_send: Vec<Envelope>,
    send_binary_after: bool,
) -> (
    String,
    tokio::sync::Mutex<Vec<Envelope>>,
    tokio::task::JoinHandle<Vec<Envelope>>,
) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();

    let h = tokio::spawn(async move {
        let mut received = Vec::new();
        // challenge
        let (mut s1, _) = listener.accept().await.unwrap();
        let mut buf = [0u8; 2048];
        let _ = s1.read(&mut buf).await;
        let body = r#"{"nonce":"n-test","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s1
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", body.len(), body).as_bytes())
            .await;

        // token
        let (mut s2, _) = listener.accept().await.unwrap();
        let _ = s2.read(&mut buf).await;
        let tok = r#"{"access_token":"tok-test","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s2
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", tok.len(), tok).as_bytes())
            .await;

        // ws
        let (s3, _) = listener.accept().await.unwrap();
        let mut ws = tokio_tungstenite::accept_async(s3).await.unwrap();
        let hello = ws.next().await.unwrap().unwrap();
        received.push(serde_json::from_str(hello.to_text().unwrap()).unwrap());

        let welcome = Envelope {
            v: 1,
            msg_type: "welcome".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: None,
            session_id: Some("sess-t".into()),
            seq: 1,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({
                "session_id": "sess-t",
                "heartbeat_interval_ms": 15000,
                "heartbeat_timeout_ms": 45000,
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "max_frame_bytes": 1048576,
                "connection_expires_at": "2099-01-01T00:00:00Z"
            }),
            error: None,
        };
        ws.send(Message::Text(serde_json::to_string(&welcome).unwrap()))
            .await
            .unwrap();

        for f in frames_to_send {
            ws.send(Message::Text(serde_json::to_string(&f).unwrap()))
                .await
                .unwrap();
        }
        if send_binary_after {
            tokio::time::sleep(Duration::from_millis(20)).await;
            let _ = ws.send(Message::Binary(vec![0, 1, 2])).await;
        }
        while let Ok(Some(Ok(msg))) =
            tokio::time::timeout(Duration::from_millis(600), ws.next()).await
        {
            if let Ok(txt) = msg.to_text() {
                if let Ok(env) = serde_json::from_str::<Envelope>(txt) {
                    received.push(env);
                }
            } else if msg.is_close() {
                break;
            }
        }
        received
    });

    (
        format!("http://{}", addr),
        tokio::sync::Mutex::new(Vec::new()),
        h,
    )
}

#[tokio::test]
async fn test_node_ws_error_never_emits_complete_and_benchmark_and_drain() {
    let start_err = Envelope {
        v: 1,
        msg_type: "inference.start".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some("00000000-0000-4000-8000-000000000010".into()),
        session_id: Some("sess-t".into()),
        seq: 2,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "attempt_id": "00000000-0000-4000-8000-000000000011",
            "lease_id": "00000000-0000-4000-8000-000000000012",
            "model_id": "cordova-chat-small-v1",
            "catalog_version": "00000000-0000-4000-8000-000000000001",
            "input_token_ids": [1, 2],
            "input_tokens": 2,
            "tokenization_verified": true,
            "max_tokens": 16,
            "parameters": {"temperature": 0.7, "top_p": 1.0, "stop": [], "seed": null},
            "deadline_at": "2099-01-01T00:00:00Z",
            "kind": "user"
        }),
        error: None,
    };
    let bench = Envelope {
        v: 1,
        msg_type: "benchmark.start".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some("00000000-0000-4000-8000-000000000020".into()),
        session_id: Some("sess-t".into()),
        seq: 3,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "benchmark_id": "00000000-0000-4000-8000-000000000021",
            "model_id": "cordova-chat-small-v1",
            "catalog_version": "00000000-0000-4000-8000-000000000001",
            "input_token_ids": [1, 2, 3],
            "max_tokens": 16,
            "seed": 42,
            "required_concurrency": 2,
            "leases": [
                {"slot_index": 0, "lease_id": "00000000-0000-4000-8000-000000000022"},
                {"slot_index": 1, "lease_id": "00000000-0000-4000-8000-000000000023"}
            ],
            "deadline_at": "2099-01-01T00:00:00Z"
        }),
        error: None,
    };
    let drain = Envelope {
        v: 1,
        msg_type: "drain".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some("req-drain".into()),
        session_id: Some("sess-t".into()),
        seq: 4,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({"deadline_at": "2099-01-01T00:00:00Z", "reason": "maintenance"}),
        error: None,
    };

    let (origin, _, srv) =
        spawn_mock_node_control_server(vec![start_err, bench, drain], true).await;
    let cfg = NodeConfig {
        server_origin: origin,
        node_id: "node-x".into(),
        node_secret: "sec-x".into(),
        install_salt: "salt-x".into(),
    };
    let bk = Arc::new(SentinelBackend { mode: "error" });
    let http = reqwest::Client::new();
    let (_shut_tx, mut shut_rx) = tokio::sync::watch::channel(false);

    // Binary frame sent by server terminates session cleanly with error
    let res = run_one_session_with_options(
        &http,
        &cfg,
        bk,
        None,
        &ClientOptions {
            allow_insecure_transport: true,
            ..Default::default()
        },
        &mut shut_rx,
    )
    .await;
    assert!(res.is_err());

    let received = srv.await.unwrap();
    let types: HashSet<String> = received.iter().map(|e| e.msg_type.clone()).collect();
    assert!(types.contains("hello"));
    assert!(types.contains("heartbeat"));
    assert!(types.contains("error"));
    assert!(!types.contains("inference.complete"));
    assert!(types.contains("drain.ack"));

    // Verify error for failed attempt had code="inference_failed"
    let err_env = received
        .iter()
        .find(|e| {
            e.msg_type == "error"
                && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000010")
        })
        .expect("expected C3 error envelope on backend error");
    assert_eq!(err_env.error.as_ref().unwrap().code, "inference_failed");
}

#[tokio::test]
async fn test_node_privacy_no_sentinel_written_to_disk_or_config() {
    let dir = std::env::temp_dir().join(format!("cordova-node-privacy-{}", uuid::Uuid::new_v4()));
    let cfg_path = dir.join("cfg/config.json");
    let model_dir = dir.join("models");
    std::fs::create_dir_all(&model_dir).unwrap();

    let cfg = NodeConfig {
        server_origin: "http://127.0.0.1:1".into(),
        node_id: "node-priv".into(),
        node_secret: "sec-priv".into(),
        install_salt: "salt-priv".into(),
    };
    save_config_with_keyring(&cfg_path, &cfg, false).unwrap();

    let inf = Envelope {
        v: 1,
        msg_type: "inference.start".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some("00000000-0000-4000-8000-000000000030".into()),
        session_id: Some("sess-t".into()),
        seq: 2,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "attempt_id": "00000000-0000-4000-8000-000000000031",
            "lease_id": "00000000-0000-4000-8000-000000000032",
            "model_id": "cordova-chat-small-v1",
            "catalog_version": "00000000-0000-4000-8000-000000000001",
            "input_token_ids": [1, 2, 3],
            "input_tokens": 3,
            "tokenization_verified": true,
            "max_tokens": 16,
            "parameters": {"temperature": 0.7, "top_p": 1.0, "stop": [], "seed": null},
            "deadline_at": "2099-01-01T00:00:00Z",
            "kind": "user"
        }),
        error: None,
    };

    let (origin, _, srv) = spawn_mock_node_control_server(vec![inf], false).await;
    let mut run_cfg = cfg.clone();
    run_cfg.server_origin = origin;
    let bk = Arc::new(SentinelBackend { mode: "ok" });
    let mgr = Arc::new(ModelManager::new(
        model_dir.clone(),
        1024 * 1024,
        None,
        DownloadPolicy::default(),
        None,
        None,
    ));
    mgr.seed_local_model(ModelRecord {
        model_id: "cordova-chat-small-v1".into(),
        state: cordova_contracts::NodeModelState::Loaded,
        artifact_sha256: None,
        tokenizer_sha256: None,
        template_sha256: None,
        rollback_sha256: None,
        artifact_path: None,
        size_bytes: 0,
        active_leases: HashSet::new(),
        max_slots: 2,
        verified_capacity_bytes: 0,
        quarantined: false,
        updated_at: chrono::Utc::now().to_rfc3339(),
    })
    .await;
    let http = reqwest::Client::new();
    let (shut_tx, mut shut_rx) = tokio::sync::watch::channel(false);

    let shut_task = tokio::spawn(async move {
        tokio::time::sleep(Duration::from_millis(250)).await;
        let _ = shut_tx.send(true);
    });
    let _ = run_one_session_with_options(
        &http,
        &run_cfg,
        bk,
        Some(mgr),
        &ClientOptions {
            allow_insecure_transport: true,
            ..Default::default()
        },
        &mut shut_rx,
    )
    .await;
    shut_task.await.unwrap();
    let _ = srv.await.unwrap();

    // Walk every file under test dir verifying zero sentinel occurrences
    fn walk_assert_clean(p: &std::path::Path) {
        for entry in std::fs::read_dir(p).unwrap() {
            let e = entry.unwrap();
            let path = e.path();
            if path.is_dir() {
                walk_assert_clean(&path);
            } else if let Ok(bytes) = std::fs::read(&path) {
                let s = String::from_utf8_lossy(&bytes);
                assert!(
                    !s.contains(SENTINEL),
                    "privacy sentinel leaked to {}",
                    path.display()
                );
            }
        }
    }
    walk_assert_clean(&dir);
    let _ = std::fs::remove_dir_all(dir);
}

struct ControlledSlotBackend {
    delay: Duration,
    cancelled_flag: Arc<std::sync::atomic::AtomicBool>,
}

impl InferenceBackend for ControlledSlotBackend {
    fn models(&self) -> Vec<cordova_contracts::NodeModel> {
        vec![cordova_contracts::NodeModel {
            model_id: "cordova-chat-small-v1".into(),
            state: cordova_contracts::NodeModelState::Loaded,
            active_slots: 0,
            max_slots: 1,
            verified_capacity_bytes: 0,
            updated_at: chrono::Utc::now().to_rfc3339(),
        }]
    }

    async fn generate(
        &self,
        _req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
    ) -> anyhow::Result<()> {
        let _ = tx.send(BackendChunk::Delta("ok".into())).await;
        tokio::time::sleep(self.delay).await;
        let _ = tx
            .send(BackendChunk::Done {
                finish_reason: "stop".into(),
            })
            .await;
        Ok(())
    }

    async fn generate_cancellable(
        &self,
        _req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
        mut cancel_rx: tokio::sync::watch::Receiver<bool>,
    ) -> anyhow::Result<()> {
        let _ = tx.send(BackendChunk::Delta("start".into())).await;
        tokio::select! {
            _ = cancel_rx.changed() => {
                if *cancel_rx.borrow() {
                    self.cancelled_flag.store(true, std::sync::atomic::Ordering::SeqCst);
                    return Ok(());
                }
            }
            _ = tokio::time::sleep(self.delay) => {
                let _ = tx.send(BackendChunk::Done { finish_reason: "stop".into() }).await;
            }
        }
        Ok(())
    }
}

fn make_inf_start_env(seq: u32, req_id: &str, attempt_id: &str, lease_id: &str) -> Envelope {
    Envelope {
        v: 1,
        msg_type: "inference.start".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some(req_id.into()),
        session_id: Some("sess-t".into()),
        seq,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "attempt_id": attempt_id,
            "lease_id": lease_id,
            "model_id": "cordova-chat-small-v1",
            "catalog_version": "00000000-0000-4000-8000-000000000001",
            "input_token_ids": [1, 2, 3],
            "input_tokens": 3,
            "tokenization_verified": true,
            "max_tokens": 16,
            "parameters": {"temperature": 0.7, "top_p": 1.0, "stop": [], "seed": null},
            "deadline_at": "2099-01-01T00:00:00Z",
            "kind": "user"
        }),
        error: None,
    }
}

async fn make_mgr_with_model(dir: &std::path::Path, max_slots: u32) -> Arc<ModelManager> {
    let model_dir = dir.join("models");
    std::fs::create_dir_all(&model_dir).unwrap();
    let mgr = Arc::new(ModelManager::new(
        model_dir,
        1024 * 1024,
        None,
        DownloadPolicy::default(),
        None,
        None,
    ));
    mgr.seed_local_model(ModelRecord {
        model_id: "cordova-chat-small-v1".into(),
        state: cordova_contracts::NodeModelState::Loaded,
        artifact_sha256: None,
        tokenizer_sha256: None,
        template_sha256: None,
        rollback_sha256: None,
        artifact_path: None,
        size_bytes: 0,
        active_leases: HashSet::new(),
        max_slots,
        verified_capacity_bytes: 0,
        quarantined: false,
        updated_at: chrono::Utc::now().to_rfc3339(),
    })
    .await;
    mgr
}

#[tokio::test]
async fn test_ws_client_enforces_model_lease_and_strict_c3_validation() {
    let dir = std::env::temp_dir().join(format!("cordova-lease-{}", uuid::Uuid::new_v4()));
    let mgr = make_mgr_with_model(&dir, 1).await;

    let inf1 = make_inf_start_env(
        2,
        "00000000-0000-4000-8000-000000000101",
        "00000000-0000-4000-8000-000000000111",
        "00000000-0000-4000-8000-000000000121",
    );
    let inf2_overflow = make_inf_start_env(
        3,
        "00000000-0000-4000-8000-000000000102",
        "00000000-0000-4000-8000-000000000112",
        "00000000-0000-4000-8000-000000000122",
    );
    let mut bad_extra_field = make_inf_start_env(
        4,
        "00000000-0000-4000-8000-000000000103",
        "00000000-0000-4000-8000-000000000113",
        "00000000-0000-4000-8000-000000000123",
    );
    bad_extra_field.payload["unexpected_extra_field"] = serde_json::json!(true);
    let bad_uuid = make_inf_start_env(
        5,
        "00000000-0000-4000-8000-000000000104",
        "not-a-uuid-v4",
        "00000000-0000-4000-8000-000000000124",
    );

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let frames = vec![inf1, inf2_overflow, bad_extra_field, bad_uuid];
    let srv = tokio::spawn(async move {
        let mut buf = [0u8; 2048];
        let (mut s1, _) = listener.accept().await.unwrap();
        let _ = s1.read(&mut buf).await;
        let b1 = r#"{"nonce":"n-lease","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s1
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b1.len(), b1).as_bytes())
            .await;

        let (mut s2, _) = listener.accept().await.unwrap();
        let _ = s2.read(&mut buf).await;
        let b2 = r#"{"access_token":"tok-lease","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s2
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b2.len(), b2).as_bytes())
            .await;

        let (s3, _) = listener.accept().await.unwrap();
        let mut ws = tokio_tungstenite::accept_async(s3).await.unwrap();
        let mut received = Vec::new();
        let hello = ws.next().await.unwrap().unwrap();
        received.push(serde_json::from_str::<Envelope>(hello.to_text().unwrap()).unwrap());

        let welcome = Envelope {
            v: 1,
            msg_type: "welcome".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: None,
            session_id: Some("sess-t".into()),
            seq: 1,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({
                "session_id": "sess-t",
                "heartbeat_interval_ms": 15000,
                "heartbeat_timeout_ms": 45000,
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "max_frame_bytes": 1048576,
                "connection_expires_at": "2099-01-01T00:00:00Z"
            }),
            error: None,
        };
        ws.send(Message::Text(serde_json::to_string(&welcome).unwrap()))
            .await
            .unwrap();

        for f in frames {
            ws.send(Message::Text(serde_json::to_string(&f).unwrap()))
                .await
                .unwrap();
        }

        let deadline = tokio::time::Instant::now() + Duration::from_secs(5);
        loop {
            let has_complete = received.iter().any(|e| {
                e.msg_type == "inference.complete"
                    && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000101")
            });
            let has_e2 = received.iter().any(|e| {
                e.msg_type == "error"
                    && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000102")
            });
            let has_e3 = received.iter().any(|e| {
                e.msg_type == "error"
                    && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000103")
            });
            let has_e4 = received.iter().any(|e| {
                e.msg_type == "error"
                    && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000104")
            });
            if (has_complete && has_e2 && has_e3 && has_e4)
                || tokio::time::Instant::now() >= deadline
            {
                break;
            }
            match tokio::time::timeout(Duration::from_millis(500), ws.next()).await {
                Ok(Some(Ok(msg))) => {
                    if let Ok(txt) = msg.to_text() {
                        if let Ok(env) = serde_json::from_str::<Envelope>(txt) {
                            received.push(env);
                        }
                    } else if msg.is_close() {
                        break;
                    }
                }
                _ => break,
            }
        }
        let _ = ws.close(None).await;
        received
    });

    let cfg = NodeConfig {
        server_origin: format!("http://{}", addr),
        node_id: "node-lease".into(),
        node_secret: "sec-lease".into(),
        install_salt: "salt-lease".into(),
    };
    let cancelled = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let bk = Arc::new(ControlledSlotBackend {
        delay: Duration::from_millis(120),
        cancelled_flag: cancelled,
    });
    let http = reqwest::Client::new();
    let (_shut_tx, mut shut_rx) = tokio::sync::watch::channel(false);

    let _ = run_one_session_with_options(
        &http,
        &cfg,
        bk,
        Some(mgr.clone()),
        &ClientOptions {
            allow_insecure_transport: true,
            ..Default::default()
        },
        &mut shut_rx,
    )
    .await;
    let received = srv.await.unwrap();

    // Attempt 1 succeeded
    assert!(received.iter().any(|e| {
        e.msg_type == "inference.accepted"
            && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000101")
    }));
    assert!(received.iter().any(|e| {
        e.msg_type == "inference.complete"
            && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000101")
    }));

    // Attempt 2 overflowed max_slots=1 -> no_capacity, never inference.accepted
    assert!(!received.iter().any(|e| {
        e.msg_type == "inference.accepted"
            && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000102")
    }));
    let err2 = received
        .iter()
        .find(|e| {
            e.msg_type == "error"
                && e.request_id.as_deref() == Some("00000000-0000-4000-8000-000000000102")
        })
        .expect("expected no_capacity error for second concurrent request");
    assert_eq!(err2.error.as_ref().unwrap().code, "no_capacity");

    // Attempt 3 (unknown field) & 4 (non-UUIDv4) -> invalid_message before inference.accepted
    for req_id in [
        "00000000-0000-4000-8000-000000000103",
        "00000000-0000-4000-8000-000000000104",
    ] {
        assert!(!received.iter().any(|e| {
            e.msg_type == "inference.accepted" && e.request_id.as_deref() == Some(req_id)
        }));
        let err = received
            .iter()
            .find(|e| e.msg_type == "error" && e.request_id.as_deref() == Some(req_id))
            .unwrap_or_else(|| {
                panic!("expected invalid_message error for {req_id}; received: {received:#?}")
            });
        assert_eq!(err.error.as_ref().unwrap().code, "invalid_message");
    }

    // Wait briefly for Drop lease release spawn and verify active_slots == 0
    for _ in 0..50 {
        let models = mgr.list_node_models().await;
        if models.iter().all(|m| m.active_slots == 0) {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let models = mgr.list_node_models().await;
    assert_eq!(models[0].active_slots, 0);
    let _ = std::fs::remove_dir_all(dir);
}

#[tokio::test]
async fn test_ws_client_disconnect_cancels_active_task_and_releases_leases() {
    let dir = std::env::temp_dir().join(format!("cordova-disc-{}", uuid::Uuid::new_v4()));
    let mgr = make_mgr_with_model(&dir, 1).await;

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let srv = tokio::spawn(async move {
        let mut buf = [0u8; 2048];
        let (mut s1, _) = listener.accept().await.unwrap();
        let _ = s1.read(&mut buf).await;
        let b1 = r#"{"nonce":"n-disc","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s1
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b1.len(), b1).as_bytes())
            .await;

        let (mut s2, _) = listener.accept().await.unwrap();
        let _ = s2.read(&mut buf).await;
        let b2 = r#"{"access_token":"tok-disc","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s2
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b2.len(), b2).as_bytes())
            .await;

        let (s3, _) = listener.accept().await.unwrap();
        let mut ws = tokio_tungstenite::accept_async(s3).await.unwrap();
        let _ = ws.next().await;
        let welcome = Envelope {
            v: 1,
            msg_type: "welcome".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: None,
            session_id: Some("sess-t".into()),
            seq: 1,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({
                "session_id": "sess-t",
                "heartbeat_interval_ms": 15000,
                "heartbeat_timeout_ms": 45000,
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "max_frame_bytes": 1048576,
                "connection_expires_at": "2099-01-01T00:00:00Z"
            }),
            error: None,
        };
        ws.send(Message::Text(serde_json::to_string(&welcome).unwrap()))
            .await
            .unwrap();

        let slow_inf = make_inf_start_env(
            2,
            "00000000-0000-4000-8000-000000000201",
            "00000000-0000-4000-8000-000000000211",
            "00000000-0000-4000-8000-000000000221",
        );
        ws.send(Message::Text(serde_json::to_string(&slow_inf).unwrap()))
            .await
            .unwrap();

        // Wait for inference.accepted, then abruptly close WS
        while let Ok(Some(Ok(msg))) =
            tokio::time::timeout(Duration::from_millis(500), ws.next()).await
        {
            if let Ok(txt) = msg.to_text() {
                if txt.contains("inference.accepted") {
                    break;
                }
            }
        }
        let _ = ws.close(None).await;
    });

    let cfg = NodeConfig {
        server_origin: format!("http://{}", addr),
        node_id: "node-disc".into(),
        node_secret: "sec-disc".into(),
        install_salt: "salt-disc".into(),
    };
    let cancelled = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let bk = Arc::new(ControlledSlotBackend {
        delay: Duration::from_secs(10),
        cancelled_flag: cancelled.clone(),
    });
    let http = reqwest::Client::new();
    let (_shut_tx, mut shut_rx) = tokio::sync::watch::channel(false);

    let _ = run_one_session_with_options(
        &http,
        &cfg,
        bk,
        Some(mgr.clone()),
        &ClientOptions {
            allow_insecure_transport: true,
            ..Default::default()
        },
        &mut shut_rx,
    )
    .await;
    srv.await.unwrap();

    assert!(
        cancelled.load(std::sync::atomic::Ordering::SeqCst),
        "disconnect must cancel active inference task instead of letting it run 10s"
    );
    for _ in 0..50 {
        let models = mgr.list_node_models().await;
        if models.iter().all(|m| m.active_slots == 0) {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let models = mgr.list_node_models().await;
    assert_eq!(models[0].active_slots, 0);
    let _ = std::fs::remove_dir_all(dir);
}

struct SeedAndQuarantineBackend {
    failed: Arc<std::sync::atomic::AtomicBool>,
    seen_seeds: Arc<std::sync::Mutex<Vec<Option<i64>>>>,
}

impl InferenceBackend for SeedAndQuarantineBackend {
    fn models(&self) -> Vec<cordova_contracts::NodeModel> {
        let failed = self.failed.load(std::sync::atomic::Ordering::SeqCst);
        vec![cordova_contracts::NodeModel {
            model_id: "cordova-chat-small-v1".into(),
            state: if failed {
                cordova_contracts::NodeModelState::Failed
            } else {
                cordova_contracts::NodeModelState::Loaded
            },
            active_slots: 0,
            max_slots: if failed { 0 } else { 1 },
            verified_capacity_bytes: 0,
            updated_at: chrono::Utc::now().to_rfc3339(),
        }]
    }

    async fn generate(
        &self,
        req: InferenceRequest,
        tx: mpsc::Sender<BackendChunk>,
    ) -> anyhow::Result<()> {
        self.seen_seeds.lock().unwrap().push(req.seed);
        let _ = tx.send(BackendChunk::Delta("ok".into())).await;
        let _ = tx
            .send(BackendChunk::Done {
                finish_reason: "stop".into(),
            })
            .await;
        Ok(())
    }
}

#[tokio::test]
async fn test_ws_catalog_get_quarantine_and_benchmark_rules() {
    let dir = std::env::temp_dir().join(format!("cordova-rst-{}", uuid::Uuid::new_v4()));
    let mgr = make_mgr_with_model(&dir, 1).await;
    let failed = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let seen_seeds = Arc::new(std::sync::Mutex::new(Vec::new()));

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let failed_srv = failed.clone();
    let srv = tokio::spawn(async move {
        let mut buf = [0u8; 2048];
        let (mut s1, _) = listener.accept().await.unwrap();
        let _ = s1.read(&mut buf).await;
        let b1 = r#"{"nonce":"n-rst","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s1
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b1.len(), b1).as_bytes())
            .await;

        let (mut s2, _) = listener.accept().await.unwrap();
        let _ = s2.read(&mut buf).await;
        let b2 = r#"{"access_token":"tok-rst","expires_at":"2099-01-01T00:00:00Z"}"#;
        let _ = s2
            .write_all(format!("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", b2.len(), b2).as_bytes())
            .await;

        let (s3, _) = listener.accept().await.unwrap();
        let mut ws = tokio_tungstenite::accept_async(s3).await.unwrap();
        let _ = ws.next().await; // hello
        let welcome = Envelope {
            v: 1,
            msg_type: "welcome".into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: None,
            session_id: Some("sess-t".into()),
            seq: 1,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload: serde_json::json!({
                "session_id": "sess-t",
                "heartbeat_interval_ms": 15000,
                "heartbeat_timeout_ms": 45000,
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "max_frame_bytes": 1048576,
                "connection_expires_at": "2099-01-01T00:00:00Z"
            }),
            error: None,
        };
        ws.send(Message::Text(serde_json::to_string(&welcome).unwrap()))
            .await
            .unwrap();

        let mut received = Vec::<Envelope>::new();
        // Expect catalog.get immediately after welcome (RST-H3).
        let next_msg = tokio::time::timeout(Duration::from_secs(2), ws.next())
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        let cat_get: Envelope = serde_json::from_str(next_msg.to_text().unwrap()).unwrap();
        assert_eq!(cat_get.msg_type, "catalog.get");
        received.push(cat_get);

        let send_env =
            |ws_seq: u32, msg_type: &str, req_id: &str, payload: serde_json::Value| Envelope {
                v: 1,
                msg_type: msg_type.into(),
                message_id: uuid::Uuid::new_v4().to_string(),
                request_id: Some(req_id.into()),
                session_id: Some("sess-t".into()),
                seq: ws_seq,
                sent_at: chrono::Utc::now().to_rfc3339(),
                payload,
                error: None,
            };

        // 1. RST-H6: expired deadline_at -> timeout error
        let bench_exp = send_env(
            2,
            "benchmark.start",
            "00000000-0000-4000-8000-000000000301",
            serde_json::json!({
                "benchmark_id": "00000000-0000-4000-8000-000000000401",
                "model_id": "cordova-chat-small-v1",
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "input_token_ids": [1, 2],
                "max_tokens": 8,
                "seed": 11,
                "required_concurrency": 1,
                "leases": [{"slot_index": 0, "lease_id": "00000000-0000-4000-8000-000000000501"}],
                "deadline_at": "2020-01-01T00:00:00Z"
            }),
        );
        ws.send(Message::Text(serde_json::to_string(&bench_exp).unwrap()))
            .await
            .unwrap();

        // 2. RST-H6: required_concurrency=2 must NOT inflate max_slots=1 -> no_capacity error
        let bench_over = send_env(
            3,
            "benchmark.start",
            "00000000-0000-4000-8000-000000000302",
            serde_json::json!({
                "benchmark_id": "00000000-0000-4000-8000-000000000402",
                "model_id": "cordova-chat-small-v1",
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "input_token_ids": [1, 2],
                "max_tokens": 8,
                "seed": 22,
                "required_concurrency": 2,
                "leases": [
                    {"slot_index": 0, "lease_id": "00000000-0000-4000-8000-000000000502"},
                    {"slot_index": 1, "lease_id": "00000000-0000-4000-8000-000000000503"}
                ],
                "deadline_at": "2099-01-01T00:00:00Z"
            }),
        );
        ws.send(Message::Text(serde_json::to_string(&bench_over).unwrap()))
            .await
            .unwrap();

        // 3. RST-H6 + RST-H7: valid benchmark forwards seed=987654
        let bench_ok = send_env(
            4,
            "benchmark.start",
            "00000000-0000-4000-8000-000000000303",
            serde_json::json!({
                "benchmark_id": "00000000-0000-4000-8000-000000000403",
                "model_id": "cordova-chat-small-v1",
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "input_token_ids": [1, 2],
                "max_tokens": 8,
                "seed": 987654,
                "required_concurrency": 1,
                "leases": [{"slot_index": 0, "lease_id": "00000000-0000-4000-8000-000000000504"}],
                "deadline_at": "2099-01-01T00:00:00Z"
            }),
        );
        ws.send(Message::Text(serde_json::to_string(&bench_ok).unwrap()))
            .await
            .unwrap();

        // Wait for benchmark.result before sending duplicate benchmark_id & quarantine query.
        let mut saw_bench_res = false;
        while let Ok(Some(Ok(msg))) = tokio::time::timeout(Duration::from_secs(2), ws.next()).await
        {
            if let Ok(txt) = msg.to_text() {
                let e: Envelope = serde_json::from_str(txt).unwrap();
                let is_res = e.msg_type == "benchmark.result";
                received.push(e);
                if is_res {
                    saw_bench_res = true;
                    break;
                }
            }
        }
        assert!(saw_bench_res, "expected benchmark.result");

        // 4. RST-H6: duplicate benchmark_id -> replayed_message error
        let bench_dup = send_env(
            5,
            "benchmark.start",
            "00000000-0000-4000-8000-000000000304",
            serde_json::json!({
                "benchmark_id": "00000000-0000-4000-8000-000000000403",
                "model_id": "cordova-chat-small-v1",
                "catalog_version": "00000000-0000-4000-8000-000000000001",
                "input_token_ids": [1, 2],
                "max_tokens": 8,
                "seed": 987654,
                "required_concurrency": 1,
                "leases": [{"slot_index": 0, "lease_id": "00000000-0000-4000-8000-000000000505"}],
                "deadline_at": "2099-01-01T00:00:00Z"
            }),
        );
        ws.send(Message::Text(serde_json::to_string(&bench_dup).unwrap()))
            .await
            .unwrap();

        // 5. RST-H4: flip backend to Failed -> model.query must report absent/max_slots:0/quarantined
        failed_srv.store(true, std::sync::atomic::Ordering::SeqCst);
        let m_query = send_env(
            6,
            "model.query",
            "00000000-0000-4000-8000-000000000305",
            serde_json::json!({
                "model_id": "cordova-chat-small-v1",
                "catalog_version": "00000000-0000-4000-8000-000000000001"
            }),
        );
        ws.send(Message::Text(serde_json::to_string(&m_query).unwrap()))
            .await
            .unwrap();

        while let Ok(Some(Ok(msg))) = tokio::time::timeout(Duration::from_secs(2), ws.next()).await
        {
            if let Ok(txt) = msg.to_text() {
                let e: Envelope = serde_json::from_str(txt).unwrap();
                let is_state = e.msg_type == "model.state";
                received.push(e);
                if is_state {
                    break;
                }
            }
        }
        let _ = ws.close(None).await;
        received
    });

    let cfg = NodeConfig {
        server_origin: format!("http://{}", addr),
        node_id: "node-rst".into(),
        node_secret: "sec-rst".into(),
        install_salt: "salt-rst".into(),
    };
    let bk = Arc::new(SeedAndQuarantineBackend {
        failed: failed.clone(),
        seen_seeds: seen_seeds.clone(),
    });
    let http = reqwest::Client::new();
    let (_shut_tx, mut shut_rx) = tokio::sync::watch::channel(false);
    let _ = run_one_session_with_options(
        &http,
        &cfg,
        bk,
        Some(mgr.clone()),
        &ClientOptions {
            allow_insecure_transport: true,
            ..Default::default()
        },
        &mut shut_rx,
    )
    .await;

    let received = srv.await.unwrap();
    let find_err = |req_id: &str| {
        received
            .iter()
            .find(|e| e.request_id.as_deref() == Some(req_id))
            .and_then(|e| e.error.as_ref())
            .map(|er| er.code.as_str())
    };
    assert_eq!(
        find_err("00000000-0000-4000-8000-000000000301"),
        Some("timeout")
    );
    assert_eq!(
        find_err("00000000-0000-4000-8000-000000000302"),
        Some("no_capacity")
    );
    assert_eq!(
        find_err("00000000-0000-4000-8000-000000000304"),
        Some("replayed_message")
    );
    assert_eq!(*seen_seeds.lock().unwrap(), vec![Some(987654)]);

    let state = received
        .iter()
        .find(|e| e.msg_type == "model.state")
        .expect("expected model.state");
    assert_eq!(state.payload["state"], "absent");
    assert_eq!(state.payload["max_slots"], 0);
    assert_eq!(state.payload["reason_code"], "quarantined");

    let q_mgr = mgr.query_model_state("cordova-chat-small-v1").await;
    assert_eq!(q_mgr.max_slots, 0);
    assert_eq!(q_mgr.reason_code.as_deref(), Some("quarantined"));
    let _ = std::fs::remove_dir_all(dir);
}
