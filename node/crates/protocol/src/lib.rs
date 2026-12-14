#![forbid(unsafe_code)]

use serde::{Deserialize, Serialize};
use serde_json::Value;
use thiserror::Error;

pub use cordova_contracts::*;

pub const MAX_FRAME_BYTES: usize = 1_048_576;
pub const MAX_DELTA_TEXT_BYTES: usize = 16_384;
pub const OUTGOING_QUEUE_MAX_FRAMES: usize = 32;
pub const OUTGOING_QUEUE_MAX_BYTES: usize = 524_288;

#[derive(Debug, Error)]
pub enum ProtocolError {
    #[error("oversize websocket frame ({0} > {MAX_FRAME_BYTES} bytes)")]
    OversizeFrame(usize),
    #[error("oversize inference delta ({0} > {MAX_DELTA_TEXT_BYTES} bytes)")]
    OversizeDelta(usize),
    #[error("duplicate JSON key: {0}")]
    DuplicateKey(String),
    #[error("malformed JSON envelope: {0}")]
    MalformedJson(String),
    #[error("unsupported protocol version: {0}")]
    UnsupportedVersion(u8),
    #[error("invalid or non-monotonic seq (got {got}, expected {expected})")]
    BadSequence { got: u32, expected: u32 },
    #[error("stale or missing session_id")]
    StaleSession,
    #[error("unknown or disallowed message type: {0}")]
    UnknownMessageType(String),
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct EnvelopeError {
    pub code: String,
    pub message: String,
    pub retryable: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Envelope {
    pub v: u8,
    #[serde(rename = "type")]
    pub msg_type: String,
    pub message_id: String,
    pub request_id: Option<String>,
    pub session_id: Option<String>,
    pub seq: u32,
    pub sent_at: String,
    pub payload: Value,
    pub error: Option<EnvelopeError>,
}

pub const C3_ALLOWED_TYPES: &[&str] = &[
    "hello",
    "welcome",
    "heartbeat",
    "heartbeat.ack",
    "catalog.get",
    "catalog.snapshot",
    "model.query",
    "model.state",
    "model.load",
    "model.download",
    "model.accepted",
    "model.progress",
    "model.ready",
    "model.reject",
    "inference.start",
    "inference.accepted",
    "inference.delta",
    "inference.complete",
    "inference.cancel",
    "inference.cancelled",
    "benchmark.start",
    "benchmark.delta",
    "benchmark.result",
    "drain",
    "drain.ack",
    "goodbye",
    "error",
];

pub fn is_allowed_c3_type(msg_type: &str) -> bool {
    C3_ALLOWED_TYPES.contains(&msg_type)
}

/// Strictly validates a raw text frame for C3 constraints:
/// 1 MiB limit, duplicate JSON keys at any depth, unknown envelope fields, version == 1,
/// allowed C3 message type, monotonic `seq`, and bound `session_id` after `welcome`.
pub fn parse_and_validate_frame(
    raw: &str,
    expected_session_id: Option<&str>,
    last_in_seq: u32,
) -> Result<Envelope, ProtocolError> {
    if raw.len() > MAX_FRAME_BYTES {
        return Err(ProtocolError::OversizeFrame(raw.len()));
    }
    if let Err(ContractError::DuplicateJsonKey(k)) = reject_duplicate_json_keys(raw) {
        return Err(ProtocolError::DuplicateKey(k));
    }
    let env: Envelope =
        serde_json::from_str(raw).map_err(|e| ProtocolError::MalformedJson(e.to_string()))?;
    if env.v != 1 {
        return Err(ProtocolError::UnsupportedVersion(env.v));
    }
    if !is_allowed_c3_type(&env.msg_type) {
        return Err(ProtocolError::UnknownMessageType(env.msg_type));
    }
    if !env.payload.is_object() {
        return Err(ProtocolError::MalformedJson(
            "payload must be a JSON object".into(),
        ));
    }
    let expected_seq = last_in_seq.saturating_add(1);
    if env.seq != expected_seq {
        return Err(ProtocolError::BadSequence {
            got: env.seq,
            expected: expected_seq,
        });
    }
    if let Some(sid) = expected_session_id {
        if env.session_id.as_deref() != Some(sid) {
            return Err(ProtocolError::StaleSession);
        }
    }
    Ok(env)
}

pub fn validate_delta_text(text: &str) -> Result<(), ProtocolError> {
    if text.len() > MAX_DELTA_TEXT_BYTES {
        return Err(ProtocolError::OversizeDelta(text.len()));
    }
    Ok(())
}

pub fn sanitize_error_message(raw: &str) -> String {
    // Strip paths/multiline internals cleanly and cap length for public/C3 error envelopes.
    let single = raw.lines().next().unwrap_or("internal node error").trim();
    let mut out = String::new();
    for ch in single.chars().take(240) {
        out.push(ch);
    }
    if out.is_empty() {
        "internal node error".to_string()
    } else {
        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn mk_frame(msg_type: &str, seq: u32, session_id: Option<&str>, payload: Value) -> String {
        let env = Envelope {
            v: 1,
            msg_type: msg_type.into(),
            message_id: uuid::Uuid::new_v4().to_string(),
            request_id: Some(uuid::Uuid::new_v4().to_string()),
            session_id: session_id.map(|s| s.to_string()),
            seq,
            sent_at: chrono::Utc::now().to_rfc3339(),
            payload,
            error: None,
        };
        serde_json::to_string(&env).unwrap()
    }

    #[test]
    fn test_rejects_oversize_dup_keys_unknown_fields_seq_and_session() {
        let huge = "a".repeat(MAX_FRAME_BYTES + 10);
        assert!(matches!(
            parse_and_validate_frame(&huge, None, 0),
            Err(ProtocolError::OversizeFrame(_))
        ));

        let dup = r#"{"v":1,"type":"welcome","message_id":"m","request_id":null,"session_id":"s1","seq":1,"sent_at":"2026-01-01T00:00:00Z","payload":{"a":1,"a":2},"error":null}"#;
        assert!(matches!(
            parse_and_validate_frame(dup, None, 0),
            Err(ProtocolError::DuplicateKey(_))
        ));

        let unk = r#"{"v":1,"type":"welcome","message_id":"m","request_id":null,"session_id":"s1","seq":1,"sent_at":"2026-01-01T00:00:00Z","payload":{},"error":null,"extra":1}"#;
        assert!(matches!(
            parse_and_validate_frame(unk, None, 0),
            Err(ProtocolError::MalformedJson(_))
        ));

        let bad_ver = r#"{"v":2,"type":"welcome","message_id":"m","request_id":null,"session_id":"s1","seq":1,"sent_at":"2026-01-01T00:00:00Z","payload":{},"error":null}"#;
        assert!(matches!(
            parse_and_validate_frame(bad_ver, None, 0),
            Err(ProtocolError::UnsupportedVersion(2))
        ));

        let good = mk_frame("heartbeat.ack", 2, Some("s1"), serde_json::json!({}));
        assert!(parse_and_validate_frame(&good, Some("s1"), 1).is_ok());
        assert!(matches!(
            parse_and_validate_frame(&good, Some("s1"), 2),
            Err(ProtocolError::BadSequence {
                got: 2,
                expected: 3
            })
        ));
        assert!(matches!(
            parse_and_validate_frame(&good, Some("s-other"), 1),
            Err(ProtocolError::StaleSession)
        ));
    }

    #[test]
    fn test_fuzz_regression_corpus() {
        let deep_arr = "[".repeat(10_000);
        let deep_obj = "{\"a\":".repeat(5_000);
        let samples = [
            "",
            "{}",
            "[]",
            "\"str\"",
            r#"{"v":1,"type":"evil.unknown","message_id":"1","request_id":null,"session_id":null,"seq":1,"sent_at":"x","payload":{},"error":null}"#,
            r#"{"v":1,"type":"welcome","message_id":"1","request_id":null,"session_id":null,"seq":0,"sent_at":"x","payload":{},"error":null}"#,
            r#"{"v":1,"type":"welcome","message_id":"1","request_id":null,"session_id":null,"seq":1,"sent_at":"x","payload":[],"error":null}"#,
            deep_arr.as_str(),
            deep_obj.as_str(),
        ];
        for s in samples {
            assert!(parse_and_validate_frame(s, None, 0).is_err());
        }
    }
}
