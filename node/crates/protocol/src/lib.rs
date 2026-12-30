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
    #[error("sequence number exhausted")]
    SequenceOverflow,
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

/// Validates an RFC 3339 date-time string without extra crate dependencies.
pub fn is_valid_rfc3339(s: &str) -> bool {
    let b = s.as_bytes();
    // Minimum: YYYY-MM-DDTHH:MM:SSZ (20 bytes)
    if b.len() < 20 {
        return false;
    }
    let digits = |slice: &[u8]| slice.iter().all(|c| c.is_ascii_digit());
    if !digits(&b[0..4])
        || b[4] != b'-'
        || !digits(&b[5..7])
        || b[7] != b'-'
        || !digits(&b[8..10])
        || !matches!(b[10], b'T' | b't' | b' ')
        || !digits(&b[11..13])
        || b[13] != b':'
        || !digits(&b[14..16])
        || b[16] != b':'
        || !digits(&b[17..19])
    {
        return false;
    }
    let month: u8 = (b[5] - b'0') * 10 + (b[6] - b'0');
    let day: u8 = (b[8] - b'0') * 10 + (b[9] - b'0');
    let hour: u8 = (b[11] - b'0') * 10 + (b[12] - b'0');
    let min: u8 = (b[14] - b'0') * 10 + (b[15] - b'0');
    let sec: u8 = (b[17] - b'0') * 10 + (b[18] - b'0');
    if !(1..=12).contains(&month) || !(1..=31).contains(&day) || hour > 23 || min > 59 || sec > 60 {
        return false;
    }
    let mut i = 19;
    if i < b.len() && b[i] == b'.' {
        i += 1;
        let frac_start = i;
        while i < b.len() && b[i].is_ascii_digit() {
            i += 1;
        }
        if i == frac_start {
            return false;
        }
    }
    if i >= b.len() {
        return false;
    }
    if matches!(b[i], b'Z' | b'z') {
        return i + 1 == b.len();
    }
    if matches!(b[i], b'+' | b'-') {
        if i + 6 != b.len() || b[i + 3] != b':' {
            return false;
        }
        if !digits(&b[i + 1..i + 3]) || !digits(&b[i + 4..i + 6]) {
            return false;
        }
        let oh: u8 = (b[i + 1] - b'0') * 10 + (b[i + 2] - b'0');
        let om: u8 = (b[i + 4] - b'0') * 10 + (b[i + 5] - b'0');
        return oh <= 23 && om <= 59;
    }
    false
}

/// Strictly validates a raw text frame for C3 constraints:
/// 1 MiB limit, duplicate JSON keys at any depth, unknown envelope fields, version == 1,
/// allowed C3 message type, valid UUIDv4 `message_id`, RFC 3339 `sent_at`, monotonic `seq`,
/// and bound `session_id` after `welcome`.
pub fn parse_and_validate_frame(
    raw: &str,
    expected_session_id: Option<&str>,
    last_in_seq: u32,
) -> Result<Envelope, ProtocolError> {
    if raw.len() > MAX_FRAME_BYTES {
        return Err(ProtocolError::OversizeFrame(raw.len()));
    }
    if let Err(err) = reject_duplicate_json_keys(raw) {
        return match err {
            ContractError::DuplicateJsonKey(k) => Err(ProtocolError::DuplicateKey(k)),
            other => Err(ProtocolError::MalformedJson(other.to_string())),
        };
    }
    let env: Envelope =
        serde_json::from_str(raw).map_err(|e| ProtocolError::MalformedJson(e.to_string()))?;
    if env.v != 1 {
        return Err(ProtocolError::UnsupportedVersion(env.v));
    }
    if !is_allowed_c3_type(&env.msg_type) {
        return Err(ProtocolError::UnknownMessageType(env.msg_type));
    }
    if !is_valid_uuid_v4(&env.message_id) {
        return Err(ProtocolError::MalformedJson(
            "message_id must be a valid UUIDv4".into(),
        ));
    }
    if !is_valid_rfc3339(&env.sent_at) {
        return Err(ProtocolError::MalformedJson(
            "sent_at must be a valid RFC 3339 timestamp".into(),
        ));
    }
    if !env.payload.is_object() {
        return Err(ProtocolError::MalformedJson(
            "payload must be a JSON object".into(),
        ));
    }
    let Some(expected_seq) = last_in_seq.checked_add(1) else {
        return Err(ProtocolError::SequenceOverflow);
    };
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

pub fn decode_payload<T: serde::de::DeserializeOwned>(payload: &Value) -> Result<T, ProtocolError> {
    serde_json::from_value(payload.clone()).map_err(|e| ProtocolError::MalformedJson(e.to_string()))
}

pub fn sanitize_error_message(raw: &str) -> String {
    let low = raw.to_ascii_lowercase();
    if low.contains("quarantined") {
        return "local model quarantined pending reload after slot cleanup failure".to_string();
    }
    if low.contains("unverified") || low.contains("synthetic") {
        return "server tokenization is unverified".to_string();
    }
    if low.contains("unreachable") {
        return "inference backend unreachable".to_string();
    }
    if low.contains("slot cleanup") || low.contains("slot erase") {
        return "slot cleanup failed".to_string();
    }
    if low.contains("output limit") || low.contains("oversize") || low.contains("exceeded") {
        return "inference output limit exceeded".to_string();
    }
    if low.contains("timeout") || low.contains("deadline") {
        return "inference timeout".to_string();
    }
    if low.contains("draining") || low.contains("no spare slot") || low.contains("capacity") {
        return "node has no spare capacity".to_string();
    }
    if low.contains("catalog_mismatch") || low.contains("catalog version") {
        return "catalog version mismatch".to_string();
    }
    if low.contains("model") && (low.contains("unknown") || low.contains("not loaded")) {
        return "model unavailable".to_string();
    }
    if low.contains("duplicate") || low.contains("malformed") || low.contains("invalid") {
        return "invalid protocol or backend payload".to_string();
    }
    "internal node error".to_string()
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

        let bad_mid = r#"{"v":1,"type":"welcome","message_id":"not-a-uuid","request_id":null,"session_id":"s1","seq":1,"sent_at":"2026-01-01T00:00:00Z","payload":{},"error":null}"#;
        assert!(matches!(
            parse_and_validate_frame(bad_mid, None, 0),
            Err(ProtocolError::MalformedJson(_))
        ));

        let bad_ts = r#"{"v":1,"type":"welcome","message_id":"550e8400-e29b-41d4-a716-446655440000","request_id":null,"session_id":"s1","seq":1,"sent_at":"not-a-timestamp","payload":{},"error":null}"#;
        assert!(matches!(
            parse_and_validate_frame(bad_ts, None, 0),
            Err(ProtocolError::MalformedJson(_))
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

    #[test]
    fn test_seq_overflow_and_error_sanitization_allowlist() {
        let frame = mk_frame("heartbeat.ack", u32::MAX, Some("s1"), serde_json::json!({}));
        assert!(matches!(
            parse_and_validate_frame(&frame, Some("s1"), u32::MAX),
            Err(ProtocolError::SequenceOverflow)
        ));
        let sanitized = sanitize_error_message(
            "http://127.0.0.1:8081 secret=/tmp/key data: secret prompt leak",
        );
        assert_eq!(sanitized, "internal node error");
        assert!(!sanitized.contains("127.0.0.1"));
        assert!(!sanitized.contains("secret"));
    }
}
