#![forbid(unsafe_code)]

use cordova_node::backend::{BackendChunk, InferenceBackend, InferenceRequest};
use cordova_node::config::{save_config_with_keyring, NodeConfig};
use cordova_node::ws::{run_one_session_with_options, ClientOptions, Envelope};
use cordova_node_model_manager::{DownloadPolicy, ModelManager};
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
            payload: serde_json::json!({"session_id": "sess-t"}),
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
        request_id: Some("req-err".into()),
        session_id: Some("sess-t".into()),
        seq: 2,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "attempt_id": "att-err",
            "lease_id": "lease-err",
            "model_id": "cordova-chat-small-v1",
            "input_token_ids": [1, 2],
            "tokenization_verified": true,
            "max_tokens": 16,
            "parameters": {"temperature": 0.7, "top_p": 1.0, "stop": []}
        }),
        error: None,
    };
    let bench = Envelope {
        v: 1,
        msg_type: "benchmark.start".into(),
        message_id: uuid::Uuid::new_v4().to_string(),
        request_id: Some("req-bench".into()),
        session_id: Some("sess-t".into()),
        seq: 3,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "benchmark_id": "b-1",
            "model_id": "cordova-chat-small-v1",
            "catalog_version": "00000000-0000-4000-8000-000000000001",
            "input_token_ids": [1, 2, 3],
            "max_tokens": 16,
            "seed": 42,
            "required_concurrency": 2,
            "leases": [
                {"slot_index": 0, "lease_id": "bl-0"},
                {"slot_index": 1, "lease_id": "bl-1"}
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
        &ClientOptions::default(),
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
        .find(|e| e.msg_type == "error" && e.request_id.as_deref() == Some("req-err"))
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
        request_id: Some("req-priv".into()),
        session_id: Some("sess-t".into()),
        seq: 2,
        sent_at: chrono::Utc::now().to_rfc3339(),
        payload: serde_json::json!({
            "attempt_id": "att-priv",
            "lease_id": "lease-priv",
            "model_id": "cordova-chat-small-v1",
            "input_token_ids": [1, 2, 3],
            "tokenization_verified": true,
            "max_tokens": 16,
            "parameters": {"temperature": 0.7, "top_p": 1.0, "stop": []}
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
        &ClientOptions::default(),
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
