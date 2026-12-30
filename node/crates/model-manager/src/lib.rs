#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use chrono::Utc;
use cordova_node_protocol::{
    is_valid_uuid_v4, CatalogManifest, Hash, ModelAcceptedPayload, ModelProgressPayload,
    ModelReadyPayload, ModelRejectPayload, ModelStatePayload, NodeModel, NodeModelState,
};
use cordova_node_proxy::build_http_client_pinned;
use ed25519_dalek::{Signature, Verifier, VerifyingKey};
use futures_util::StreamExt;
use reqwest::StatusCode;
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::fs::{self, OpenOptions};
use std::io::Write;
use std::net::{IpAddr, SocketAddr};
use std::path::{Component, Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::Mutex;
use url::{Host, Url};

pub const DEFAULT_MAX_DISK_BYTES: u64 = 20 * 1024 * 1024 * 1024;
const MAX_SEEN_COMMANDS: usize = 4096;
static TEMP_PART_SEQ: AtomicU64 = AtomicU64::new(1);

#[cfg(unix)]
fn unix_o_nofollow_flag() -> i32 {
    #[cfg(all(target_os = "linux", any(target_arch = "x86_64", target_arch = "x86")))]
    {
        return 0o0400000;
    }
    #[cfg(all(target_os = "linux", any(target_arch = "aarch64", target_arch = "arm")))]
    {
        return 0o0100000;
    }
    #[cfg(any(
        target_os = "macos",
        target_os = "freebsd",
        target_os = "openbsd",
        target_os = "netbsd",
        target_os = "dragonfly"
    ))]
    {
        return 0x0100;
    }
    #[allow(unreachable_code)]
    0
}

/// Creates a brand-new unique temporary `.gguf.part` file in `dir` using `create_new(true)`
/// (`0600` on Unix) so it can never follow a pre-existing symlink or collide with another writer.
fn create_unique_temp_part(
    dir: &Path,
    model_id: &str,
    sha256: &str,
) -> Result<(PathBuf, fs::File)> {
    fs::create_dir_all(dir)?;
    let seq = TEMP_PART_SEQ.fetch_add(1, Ordering::Relaxed);
    let nanos = Utc::now().timestamp_nanos_opt().unwrap_or_default();
    let name = format!(
        ".{model_id}-{sha256}.tmp-{}-{seq}-{nanos}.gguf.part",
        std::process::id()
    );
    let path = dir.join(name);
    let mut opts = OpenOptions::new();
    opts.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600);
    }
    let file = opts.open(&path)?;
    Ok((path, file))
}

/// Opens an existing `.gguf.part` file for HTTP 206 resume without creating a new file
/// and refusing symlinks (`O_NOFOLLOW` on Unix) to eliminate symlink TOCTOU races.
fn open_existing_part_nofollow(path: &Path, expected_len: u64) -> Result<fs::File> {
    let mut opts = OpenOptions::new();
    opts.write(true).append(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        let flag = unix_o_nofollow_flag();
        if flag != 0 {
            opts.custom_flags(flag);
        }
    }
    let file = opts.open(path)?;
    let meta = file.metadata()?;
    if meta.file_type().is_symlink() || !meta.is_file() {
        bail!(
            "partial artifact path {} must be a regular non-symlink file",
            path.display()
        );
    }
    if meta.len() != expected_len {
        bail!(
            "partial artifact {} size changed before resume (got {} expected {})",
            path.display(),
            meta.len(),
            expected_len
        );
    }
    Ok(file)
}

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

#[derive(Debug, Clone)]
pub struct ModelRecord {
    pub model_id: String,
    pub state: NodeModelState,
    pub artifact_sha256: Option<String>,
    pub tokenizer_sha256: Option<String>,
    pub template_sha256: Option<String>,
    pub rollback_sha256: Option<String>,
    pub artifact_path: Option<PathBuf>,
    pub size_bytes: u64,
    pub active_leases: HashSet<String>,
    pub max_slots: u32,
    pub verified_capacity_bytes: u64,
    pub quarantined: bool,
    pub updated_at: String,
}

#[derive(Debug, Clone, Default)]
pub struct DownloadPolicy {
    pub allowed_hosts: Vec<String>,
    pub allow_loopback_http_for_tests: bool,
}

fn write_canonical_json_value(val: &serde_json::Value, out: &mut String) -> Result<()> {
    match val {
        serde_json::Value::Null => out.push_str("null"),
        serde_json::Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        serde_json::Value::Number(n) => out.push_str(&n.to_string()),
        serde_json::Value::String(s) => out.push_str(&serde_json::to_string(s)?),
        serde_json::Value::Array(arr) => {
            out.push('[');
            for (idx, item) in arr.iter().enumerate() {
                if idx > 0 {
                    out.push(',');
                }
                write_canonical_json_value(item, out)?;
            }
            out.push(']');
        }
        serde_json::Value::Object(map) => {
            let mut sorted: BTreeMap<&str, &serde_json::Value> = BTreeMap::new();
            for (k, v) in map {
                sorted.insert(k.as_str(), v);
            }
            out.push('{');
            for (idx, (k, v)) in sorted.into_iter().enumerate() {
                if idx > 0 {
                    out.push(',');
                }
                out.push_str(&serde_json::to_string(k)?);
                out.push(':');
                write_canonical_json_value(v, out)?;
            }
            out.push('}');
        }
    }
    Ok(())
}

fn decode_base64_standard(raw: &str) -> Result<Vec<u8>> {
    let s = raw.trim();
    if s.is_empty() || !s.len().is_multiple_of(4) {
        bail!("invalid base64 length");
    }
    let bytes = s.as_bytes();
    let pad = if bytes.ends_with(b"==") {
        2
    } else if bytes.ends_with(b"=") {
        1
    } else {
        0
    };
    let val_of = |b: u8| -> Result<u8> {
        match b {
            b'A'..=b'Z' => Ok(b - b'A'),
            b'a'..=b'z' => Ok(b - b'a' + 26),
            b'0'..=b'9' => Ok(b - b'0' + 52),
            b'+' => Ok(62),
            b'/' => Ok(63),
            _ => bail!("invalid base64 character"),
        }
    };
    let mut out = Vec::with_capacity((bytes.len() / 4) * 3);
    let (chunks, _) = bytes.as_chunks::<4>();
    for (ci, chunk) in chunks.iter().enumerate() {
        let is_last = ci + 1 == chunks.len();
        if chunk.contains(&b'=') && !is_last {
            bail!("unexpected base64 padding before end");
        }
        let a = val_of(chunk[0])?;
        let b = val_of(chunk[1])?;
        if chunk[2] == b'=' {
            if chunk[3] != b'=' || pad != 2 {
                bail!("malformed base64 padding");
            }
            if (b & 0x0f) != 0 {
                bail!("non-zero trailing bits in padded base64");
            }
            out.push((a << 2) | (b >> 4));
        } else if chunk[3] == b'=' {
            if pad != 1 {
                bail!("malformed base64 padding");
            }
            let c = val_of(chunk[2])?;
            if (c & 0x03) != 0 {
                bail!("non-zero trailing bits in padded base64");
            }
            out.push((a << 2) | (b >> 4));
            out.push((b << 4) | (c >> 2));
        } else {
            let c = val_of(chunk[2])?;
            let d = val_of(chunk[3])?;
            out.push((a << 2) | (b >> 4));
            out.push((b << 4) | (c >> 2));
            out.push((c << 6) | d);
        }
    }
    Ok(out)
}

pub fn manifest_signing_message(m: &CatalogManifest) -> Vec<u8> {
    let mut v = serde_json::to_value(m).unwrap_or_default();
    if let Some(obj) = v.as_object_mut() {
        obj.remove("signature");
    }
    let mut out = String::new();
    let _ = write_canonical_json_value(&v, &mut out);
    out.into_bytes()
}

pub fn parse_catalog_verifying_key(hex_str: &str) -> Result<VerifyingKey> {
    let raw = hex::decode(hex_str.trim()).context("decode catalog verifying key hex")?;
    let arr: [u8; 32] = raw
        .try_into()
        .map_err(|_| anyhow::anyhow!("catalog verifying key must be 32 bytes"))?;
    VerifyingKey::from_bytes(&arr).context("invalid Ed25519 catalog verifying key")
}

pub fn verify_manifest_signature(m: &CatalogManifest, verifying_key: &VerifyingKey) -> Result<()> {
    let sig_bytes =
        decode_base64_standard(m.signature.trim()).context("decode manifest base64 signature")?;
    let sig_arr: [u8; 64] = sig_bytes
        .try_into()
        .map_err(|_| anyhow::anyhow!("manifest signature must be 64 bytes"))?;
    let signature = Signature::from_bytes(&sig_arr);
    let msg = manifest_signing_message(m);
    verifying_key
        .verify(&msg, &signature)
        .context("manifest Ed25519 signature verification failed")?;
    Ok(())
}

pub fn is_forbidden_ip(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => {
            let oct = v4.octets();
            v4.is_loopback()
                || v4.is_private()
                || v4.is_link_local()
                || v4.is_broadcast()
                || v4.is_multicast()
                || v4.is_unspecified()
                || v4.is_documentation()
                || oct[0] == 0
                || (oct[0] == 100 && (oct[1] & 0b1100_0000) == 64)
                || (oct[0] == 198 && (oct[1] & 0xfe) == 18)
                || oct[0] >= 240
        }
        IpAddr::V6(v6) => {
            if let Some(v4) = v6.to_ipv4_mapped() {
                return is_forbidden_ip(IpAddr::V4(v4));
            }
            if let Some(v4) = v6.to_ipv4() {
                if !v6.is_unspecified() && !v6.is_loopback() {
                    return is_forbidden_ip(IpAddr::V4(v4));
                }
            }
            let seg = v6.segments();
            let is_ula = (seg[0] & 0xfe00) == 0xfc00;
            let is_link_local = (seg[0] & 0xffc0) == 0xfe80;
            let is_site_local = (seg[0] & 0xffc0) == 0xfec0;
            let is_6to4 = seg[0] == 0x2002;
            let is_doc = seg[0] == 0x2001 && seg[1] == 0x0db8;
            let is_nat64_well_known = seg[0] == 0x0064
                && seg[1] == 0xff9b
                && seg[2] == 0
                && seg[3] == 0
                && seg[4] == 0
                && seg[5] == 0;
            let is_nat64_local = seg[0] == 0x0064 && seg[1] == 0xff9b && seg[2] == 0x0001;
            v6.is_loopback()
                || v6.is_unspecified()
                || v6.is_multicast()
                || is_ula
                || is_link_local
                || is_site_local
                || is_6to4
                || is_doc
                || is_nat64_well_known
                || is_nat64_local
        }
    }
}

pub fn validate_download_url(raw: &str, policy: &DownloadPolicy) -> Result<Url> {
    let u = Url::parse(raw.trim()).context("invalid artifact_url")?;
    if !policy.allow_loopback_http_for_tests && u.scheme() != "https" {
        bail!("artifact URL must use https:// (got {})", u.scheme());
    }
    if policy.allow_loopback_http_for_tests && !matches!(u.scheme(), "https" | "http") {
        bail!("unsupported artifact URL scheme {}", u.scheme());
    }
    if !u.username().is_empty() || u.password().is_some() {
        bail!("artifact URL must not contain embedded credentials");
    }
    let host_str = u
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("artifact URL missing host"))?;
    if !policy.allow_loopback_http_for_tests && policy.allowed_hosts.is_empty() {
        bail!("artifact download host allowlist must not be empty");
    }
    if !policy.allowed_hosts.is_empty() && !policy.allowed_hosts.iter().any(|h| h == host_str) {
        bail!("artifact host {} not in signed catalog allowlist", host_str);
    }
    if !policy.allow_loopback_http_for_tests {
        match u.host() {
            Some(Host::Domain(dom)) => {
                if dom.trim_end_matches('.').eq_ignore_ascii_case("localhost") {
                    bail!("SSRF guard: localhost forbidden for artifact download");
                }
            }
            Some(Host::Ipv4(v4)) => {
                if is_forbidden_ip(IpAddr::V4(v4)) {
                    bail!("SSRF guard: private/loopback IP {} forbidden", v4);
                }
            }
            Some(Host::Ipv6(v6)) => {
                if is_forbidden_ip(IpAddr::V6(v6)) {
                    bail!("SSRF guard: private/loopback IPv6 {} forbidden", v6);
                }
            }
            None => bail!("artifact URL missing host"),
        }
    }
    Ok(u)
}

/// Resolves host DNS records and validates every returned address against SSRF rules before connecting.
pub async fn resolve_and_validate_url(
    url: &Url,
    policy: &DownloadPolicy,
) -> Result<Vec<SocketAddr>> {
    let port = url.port_or_known_default().unwrap_or(443);
    match url.host() {
        Some(Host::Ipv4(v4)) => {
            let ip = IpAddr::V4(v4);
            if !policy.allow_loopback_http_for_tests && is_forbidden_ip(ip) {
                bail!("SSRF guard: private/loopback IP {} forbidden", ip);
            }
            Ok(vec![SocketAddr::new(ip, port)])
        }
        Some(Host::Ipv6(v6)) => {
            let ip = IpAddr::V6(v6);
            if !policy.allow_loopback_http_for_tests && is_forbidden_ip(ip) {
                bail!("SSRF guard: private/loopback IP {} forbidden", ip);
            }
            Ok(vec![SocketAddr::new(ip, port)])
        }
        Some(Host::Domain(host)) => {
            if !policy.allow_loopback_http_for_tests
                && host.trim_end_matches('.').eq_ignore_ascii_case("localhost")
            {
                bail!("SSRF guard: localhost forbidden for artifact download");
            }
            let addrs: Vec<SocketAddr> = tokio::net::lookup_host((host, port))
                .await
                .with_context(|| format!("DNS lookup failed for {}", host))?
                .collect();
            if addrs.is_empty() {
                bail!("DNS lookup returned no addresses for {}", host);
            }
            if !policy.allow_loopback_http_for_tests {
                for addr in &addrs {
                    if is_forbidden_ip(addr.ip()) {
                        bail!(
                            "SSRF guard: host {} resolved to forbidden IP {}",
                            host,
                            addr.ip()
                        );
                    }
                }
            }
            Ok(addrs)
        }
        None => bail!("artifact URL missing host"),
    }
}

pub fn validate_slug(s: &str) -> Result<()> {
    if s.is_empty()
        || s.len() > 128
        || !s
            .bytes()
            .all(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9' | b'-'))
    {
        bail!("invalid model slug {:?}", s);
    }
    Ok(())
}

pub fn validate_sha256_hex(s: &str) -> Result<()> {
    if s.len() != 64 || !s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f')) {
        bail!("invalid SHA-256 hex digest");
    }
    Ok(())
}

/// Ensures `model_dir/<model_id>-<sha256>.gguf` never traverses or traverses symlinks out of `model_dir`.
pub fn safe_artifact_path(model_dir: &Path, model_id: &str, sha256: &str) -> Result<PathBuf> {
    validate_slug(model_id)?;
    validate_sha256_hex(sha256)?;
    fs::create_dir_all(model_dir)?;
    let meta = fs::symlink_metadata(model_dir)?;
    if meta.file_type().is_symlink() {
        bail!("model_dir {} must not be a symlink", model_dir.display());
    }
    let file_name = format!("{}-{}.gguf", model_id, sha256);
    let candidate = model_dir.join(&file_name);
    for comp in Path::new(&file_name).components() {
        if !matches!(comp, Component::Normal(_)) {
            bail!("path traversal detected in artifact path");
        }
    }
    match fs::symlink_metadata(&candidate) {
        Ok(m) => {
            if m.file_type().is_symlink() {
                bail!(
                    "artifact path {} must not be a symlink",
                    candidate.display()
                );
            }
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e.into()),
    }
    Ok(candidate)
}

pub struct ModelManager {
    pub model_dir: PathBuf,
    pub max_disk_bytes: u64,
    pub catalog_key: Option<VerifyingKey>,
    pub policy: DownloadPolicy,
    pub ca_cert: Option<PathBuf>,
    pub proxy_url: Option<String>,
    inner: Arc<Mutex<ManagerState>>,
    model_locks: Arc<Mutex<HashMap<String, Arc<Mutex<()>>>>>,
}

struct ManagerState {
    catalog_version: Option<String>,
    manifests: HashMap<String, CatalogManifest>,
    models: HashMap<String, ModelRecord>,
    reserved_bytes: HashMap<String, u64>,
    seen_commands: BoundedSeenSet,
}

fn scan_existing_models_on_disk(model_dir: &Path) -> HashMap<String, ModelRecord> {
    let mut found = HashMap::new();
    let Ok(entries) = fs::read_dir(model_dir) else {
        return found;
    };
    for ent in entries.flatten() {
        let path = ent.path();
        let Ok(meta) = fs::symlink_metadata(&path) else {
            continue;
        };
        if meta.file_type().is_symlink() || !meta.is_file() {
            continue;
        }
        let Some(name) = path.file_name().and_then(|s| s.to_str()) else {
            continue;
        };
        let Some(stem) = name.strip_suffix(".gguf") else {
            continue;
        };
        if stem.len() <= 65 {
            continue;
        }
        let split_at = stem.len() - 65;
        if stem.as_bytes()[split_at] != b'-' {
            continue;
        }
        let model_id = &stem[..split_at];
        let sha256 = &stem[split_at + 1..];
        if validate_slug(model_id).is_err() || validate_sha256_hex(sha256).is_err() {
            continue;
        }
        found.insert(
            model_id.to_string(),
            ModelRecord {
                model_id: model_id.to_string(),
                state: NodeModelState::OnDisk,
                artifact_sha256: Some(sha256.to_string()),
                tokenizer_sha256: None,
                template_sha256: None,
                rollback_sha256: None,
                artifact_path: Some(path),
                size_bytes: meta.len(),
                active_leases: HashSet::new(),
                max_slots: 1,
                verified_capacity_bytes: 0,
                quarantined: false,
                updated_at: Utc::now().to_rfc3339(),
            },
        );
    }
    found
}

async fn verify_file_sha256(path: &Path, expected_hex: &str) -> bool {
    let Ok(mut f) = tokio::fs::File::open(path).await else {
        return false;
    };
    let mut hasher = Sha256::new();
    let mut buf = vec![0u8; 64 * 1024];
    loop {
        match tokio::io::AsyncReadExt::read(&mut f, &mut buf).await {
            Ok(0) => break,
            Ok(n) => hasher.update(&buf[..n]),
            Err(_) => return false,
        }
    }
    hex::encode(hasher.finalize()) == expected_hex
}

fn validate_content_range_header(
    header_val: &str,
    expected_start: u64,
    expected_total: u64,
) -> Result<()> {
    let rest = header_val
        .trim()
        .strip_prefix("bytes ")
        .ok_or_else(|| anyhow::anyhow!("invalid Content-Range unit: {header_val}"))?;
    let (range_part, total_part) = rest
        .split_once('/')
        .ok_or_else(|| anyhow::anyhow!("invalid Content-Range format: {header_val}"))?;
    let (start_s, end_s) = range_part
        .split_once('-')
        .ok_or_else(|| anyhow::anyhow!("invalid Content-Range range: {header_val}"))?;
    let start: u64 = start_s
        .parse()
        .map_err(|_| anyhow::anyhow!("invalid Content-Range start: {header_val}"))?;
    let end: u64 = end_s
        .parse()
        .map_err(|_| anyhow::anyhow!("invalid Content-Range end: {header_val}"))?;
    let total: u64 = total_part
        .parse()
        .map_err(|_| anyhow::anyhow!("invalid Content-Range total: {header_val}"))?;
    if start != expected_start || end < start || total != expected_total || end >= total {
        bail!(
            "Content-Range mismatch: got bytes {start}-{end}/{total}, expected start={expected_start} total={expected_total}"
        );
    }
    Ok(())
}

impl ModelManager {
    pub fn new(
        model_dir: PathBuf,
        max_disk_bytes: u64,
        catalog_key: Option<VerifyingKey>,
        policy: DownloadPolicy,
        ca_cert: Option<PathBuf>,
        proxy_url: Option<String>,
    ) -> Self {
        let initial_models = scan_existing_models_on_disk(&model_dir);
        Self {
            model_dir,
            max_disk_bytes,
            catalog_key,
            policy,
            ca_cert,
            proxy_url,
            inner: Arc::new(Mutex::new(ManagerState {
                catalog_version: None,
                manifests: HashMap::new(),
                models: initial_models,
                reserved_bytes: HashMap::new(),
                seen_commands: BoundedSeenSet::new(MAX_SEEN_COMMANDS),
            })),
            model_locks: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    async fn model_lock(&self, model_id: &str) -> Arc<Mutex<()>> {
        let mut locks = self.model_locks.lock().await;
        locks
            .entry(model_id.to_string())
            .or_insert_with(|| Arc::new(Mutex::new(())))
            .clone()
    }

    pub async fn has_matching_catalog_manifest(
        &self,
        model_id: &str,
        catalog_version: &str,
    ) -> bool {
        let st = self.inner.lock().await;
        st.catalog_version.as_deref() == Some(catalog_version)
            && st.manifests.contains_key(model_id)
    }

    pub async fn apply_catalog_snapshot(
        &self,
        version: &str,
        manifests: Vec<CatalogManifest>,
    ) -> Result<()> {
        if version.is_empty() || !is_valid_uuid_v4(version) {
            bail!("invalid catalog version");
        }
        if !self.policy.allow_loopback_http_for_tests && self.catalog_key.is_none() {
            bail!("catalog signature verification key required outside dev/test mode");
        }
        for m in &manifests {
            validate_slug(&m.model.id)?;
            validate_sha256_hex(m.artifact_sha256.as_str())?;
            validate_sha256_hex(m.tokenizer_sha256.as_str())?;
            validate_sha256_hex(m.template_sha256.as_str())?;
            if let Some(vk) = &self.catalog_key {
                verify_manifest_signature(m, vk)?;
            }
            validate_download_url(&m.artifact_url, &self.policy)?;
        }

        let mut st = self.inner.lock().await;
        st.catalog_version = Some(version.to_string());
        st.manifests.clear();
        for m in manifests {
            let id = m.model.id.clone();
            st.manifests.insert(id.clone(), m);
            st.models.entry(id.clone()).or_insert_with(|| ModelRecord {
                model_id: id,
                state: NodeModelState::Absent,
                artifact_sha256: None,
                tokenizer_sha256: None,
                template_sha256: None,
                rollback_sha256: None,
                artifact_path: None,
                size_bytes: 0,
                active_leases: HashSet::new(),
                max_slots: 1,
                verified_capacity_bytes: 0,
                quarantined: false,
                updated_at: Utc::now().to_rfc3339(),
            });
        }
        Ok(())
    }

    pub async fn seed_local_model(&self, rec: ModelRecord) {
        let mut st = self.inner.lock().await;
        st.models.insert(rec.model_id.clone(), rec);
    }

    /// Registers a backend-preloaded model (mock / pre-running llama-server) so leases can be tracked.
    /// Never overwrites an existing record.
    pub async fn register_backend_model(&self, model_id: &str, max_slots: u32) {
        let mut st = self.inner.lock().await;
        st.models
            .entry(model_id.to_string())
            .or_insert_with(|| ModelRecord {
                model_id: model_id.to_string(),
                state: NodeModelState::Loaded,
                artifact_sha256: None,
                tokenizer_sha256: None,
                template_sha256: None,
                rollback_sha256: None,
                artifact_path: None,
                size_bytes: 0,
                active_leases: HashSet::new(),
                max_slots: max_slots.max(1),
                verified_capacity_bytes: 0,
                quarantined: false,
                updated_at: Utc::now().to_rfc3339(),
            });
    }

    pub async fn acquire_lease(&self, model_id: &str, lease_id: &str) -> Result<()> {
        let mut st = self.inner.lock().await;
        let rec = st
            .models
            .get_mut(model_id)
            .ok_or_else(|| anyhow::anyhow!("unknown model {}", model_id))?;
        if rec.quarantined {
            bail!("model {} is quarantined", model_id);
        }
        if !matches!(rec.state, NodeModelState::Loaded) {
            bail!("model {} not loaded", model_id);
        }
        if rec.active_leases.len() >= rec.max_slots as usize {
            bail!("model {} has no spare slot", model_id);
        }
        rec.active_leases.insert(lease_id.to_string());
        Ok(())
    }

    pub async fn release_lease(&self, model_id: &str, lease_id: &str) {
        let mut st = self.inner.lock().await;
        if let Some(rec) = st.models.get_mut(model_id) {
            rec.active_leases.remove(lease_id);
        }
    }

    pub async fn quarantine_model(&self, model_id: &str) {
        let mut st = self.inner.lock().await;
        if let Some(rec) = st.models.get_mut(model_id) {
            rec.quarantined = true;
            rec.state = NodeModelState::Failed;
            rec.updated_at = Utc::now().to_rfc3339();
        }
    }

    pub async fn list_node_models(&self) -> Vec<NodeModel> {
        let st = self.inner.lock().await;
        st.models
            .values()
            .map(|r| NodeModel {
                model_id: r.model_id.clone(),
                state: r.state.clone(),
                active_slots: r.active_leases.len() as u32,
                max_slots: r.max_slots,
                verified_capacity_bytes: r.verified_capacity_bytes,
                updated_at: r.updated_at.clone(),
            })
            .collect()
    }

    pub async fn query_model_state(&self, model_id: &str) -> ModelStatePayload {
        let st = self.inner.lock().await;
        if let Some(r) = st.models.get(model_id) {
            let state_str = match r.state {
                NodeModelState::Loaded => "loaded",
                NodeModelState::OnDisk => "on_disk",
                _ => "absent",
            };
            let is_quarantined = r.quarantined || matches!(r.state, NodeModelState::Failed);
            let reason = if is_quarantined {
                Some("quarantined".to_string())
            } else if matches!(r.state, NodeModelState::Downloading) {
                Some("downloading".to_string())
            } else if matches!(r.state, NodeModelState::Loading) {
                Some("loading".to_string())
            } else {
                None
            };
            return ModelStatePayload {
                model_id: model_id.to_string(),
                state: state_str.to_string(),
                artifact_sha256: r
                    .artifact_sha256
                    .as_deref()
                    .and_then(|s| Hash::parse(s).ok()),
                active_slots: r.active_leases.len() as u32,
                max_slots: if is_quarantined { 0 } else { r.max_slots },
                reason_code: reason,
            };
        }
        ModelStatePayload {
            model_id: model_id.to_string(),
            state: "absent".to_string(),
            artifact_sha256: None,
            active_slots: 0,
            max_slots: 0,
            reason_code: None,
        }
    }

    /// Computes total bytes of regular files in `model_dir` that are not already tracked
    /// in `tracked_paths` (e.g. `.gguf.part` or unmanaged files).
    fn untracked_disk_bytes(model_dir: &Path, tracked_paths: &HashSet<PathBuf>) -> u64 {
        let Ok(entries) = fs::read_dir(model_dir) else {
            return 0;
        };
        let mut total: u64 = 0;
        for ent in entries.flatten() {
            let path = ent.path();
            if tracked_paths.contains(&path) {
                continue;
            }
            if let Ok(meta) = fs::symlink_metadata(&path) {
                if !meta.file_type().is_symlink() && meta.is_file() {
                    total = total.saturating_add(meta.len());
                }
            }
        }
        total
    }

    /// Evicts ONLY idle (`active_leases.is_empty()`) models until at least `needed_bytes` fit within `max_disk_bytes`.
    /// Accounts for all files on disk in `model_dir` and in-flight download reservations in `reserved_bytes`.
    pub async fn ensure_disk_budget(&self, target_model: &str, needed_bytes: u64) -> Result<()> {
        if needed_bytes > self.max_disk_bytes {
            bail!(
                "disk_full: artifact {} bytes exceeds max_disk_bytes {}",
                needed_bytes,
                self.max_disk_bytes
            );
        }
        let mut st = self.inner.lock().await;
        let tracked: HashSet<PathBuf> = st
            .models
            .values()
            .filter_map(|r| r.artifact_path.clone())
            .collect();
        let extra_bytes = Self::untracked_disk_bytes(&self.model_dir, &tracked);
        Self::ensure_disk_budget_locked(
            &mut st,
            self.max_disk_bytes,
            target_model,
            needed_bytes,
            extra_bytes,
        )
    }

    fn ensure_disk_budget_locked(
        st: &mut ManagerState,
        max_disk_bytes: u64,
        target_model: &str,
        needed_bytes: u64,
        extra_disk_bytes: u64,
    ) -> Result<()> {
        if needed_bytes > max_disk_bytes {
            bail!(
                "disk_full: artifact {} bytes exceeds max_disk_bytes {}",
                needed_bytes,
                max_disk_bytes
            );
        }
        loop {
            let on_disk: u64 = st
                .models
                .values()
                .filter(|r| r.artifact_path.is_some())
                .map(|r| r.size_bytes)
                .sum();
            let reserved: u64 = st
                .reserved_bytes
                .iter()
                .filter(|(id, _)| id.as_str() != target_model)
                .map(|(_, bytes)| *bytes)
                .sum();
            let used = on_disk
                .saturating_add(extra_disk_bytes)
                .saturating_add(reserved);
            if used.saturating_add(needed_bytes) <= max_disk_bytes {
                return Ok(());
            }
            let evict_id = st
                .models
                .iter()
                .find(|(id, r)| {
                    *id != target_model && r.artifact_path.is_some() && r.active_leases.is_empty()
                })
                .map(|(id, _)| id.clone());

            let Some(eid) = evict_id else {
                bail!("disk_full: cannot evict models with active leases");
            };
            if let Some(rec) = st.models.get_mut(&eid) {
                if let Some(p) = rec.artifact_path.take() {
                    let _ = fs::remove_file(p);
                }
                rec.size_bytes = 0;
                rec.state = NodeModelState::Absent;
                rec.updated_at = Utc::now().to_rfc3339();
            }
        }
    }

    async fn reserve_disk_budget(
        &self,
        target_model: &str,
        target_part_path: Option<&Path>,
        needed_bytes: u64,
    ) -> Result<()> {
        let mut st = self.inner.lock().await;
        let mut tracked: HashSet<PathBuf> = st
            .models
            .values()
            .filter_map(|r| r.artifact_path.clone())
            .collect();
        if let Some(p) = target_part_path {
            tracked.insert(p.to_path_buf());
        }
        let extra_bytes = Self::untracked_disk_bytes(&self.model_dir, &tracked);
        Self::ensure_disk_budget_locked(
            &mut st,
            self.max_disk_bytes,
            target_model,
            needed_bytes,
            extra_bytes,
        )?;
        st.reserved_bytes
            .insert(target_model.to_string(), needed_bytes);
        Ok(())
    }

    async fn release_disk_reservation(&self, target_model: &str) {
        let mut st = self.inner.lock().await;
        st.reserved_bytes.remove(target_model);
    }

    pub async fn validate_and_begin_command(
        &self,
        model_id: &str,
        catalog_version: &str,
        command_id: &str,
        operation: &str,
    ) -> std::result::Result<(CatalogManifest, ModelAcceptedPayload), ModelRejectPayload> {
        let mut st = self.inner.lock().await;
        if st.seen_commands.contains(command_id) {
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "busy".to_string(),
                retryable: false,
            });
        }
        let cat_ok = st
            .catalog_version
            .as_deref()
            .map(|v| v == catalog_version)
            .unwrap_or(false);
        if !cat_ok {
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "catalog_mismatch".to_string(),
                retryable: false,
            });
        }
        let Some(manifest) = st.manifests.get(model_id).cloned() else {
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "catalog_mismatch".to_string(),
                retryable: false,
            });
        };
        st.seen_commands.insert(command_id.to_string());
        Ok((
            manifest,
            ModelAcceptedPayload {
                model_id: model_id.to_string(),
                command_id: command_id.to_string(),
                operation: operation.to_string(),
            },
        ))
    }

    pub async fn handle_model_download<F>(
        &self,
        model_id: &str,
        catalog_version: &str,
        command_id: &str,
        emit_progress: F,
    ) -> std::result::Result<(ModelAcceptedPayload, ModelReadyPayload), ModelRejectPayload>
    where
        F: FnMut(ModelProgressPayload),
    {
        let (_manifest, accepted) = self
            .validate_and_begin_command(model_id, catalog_version, command_id, "download")
            .await?;
        let ready = self
            .handle_model_download_after_accept(
                model_id,
                catalog_version,
                command_id,
                emit_progress,
            )
            .await?;
        Ok((accepted, ready))
    }

    pub async fn handle_model_download_after_accept<F>(
        &self,
        model_id: &str,
        catalog_version: &str,
        command_id: &str,
        mut emit_progress: F,
    ) -> std::result::Result<ModelReadyPayload, ModelRejectPayload>
    where
        F: FnMut(ModelProgressPayload),
    {
        let manifest = {
            let st = self.inner.lock().await;
            let cat_ok = st
                .catalog_version
                .as_deref()
                .map(|v| v == catalog_version)
                .unwrap_or(false);
            if !cat_ok {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "catalog_mismatch".to_string(),
                    retryable: false,
                });
            }
            let Some(m) = st.manifests.get(model_id).cloned() else {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "catalog_mismatch".to_string(),
                    retryable: false,
                });
            };
            m
        };

        let model_lock = self.model_lock(model_id).await;
        let _model_guard = model_lock.lock().await;

        let dest = match safe_artifact_path(
            &self.model_dir,
            model_id,
            manifest.artifact_sha256.as_str(),
        ) {
            Ok(p) => p,
            Err(_) => {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "download_failed".to_string(),
                    retryable: false,
                });
            }
        };
        let target_part = dest.with_extension("gguf.part");

        if let Err(e) = self
            .reserve_disk_budget(model_id, Some(&target_part), manifest.artifact_size_bytes)
            .await
        {
            let code = if e.to_string().contains("disk_full") {
                "disk_full"
            } else {
                "download_failed"
            };
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: code.to_string(),
                retryable: false,
            });
        }

        let (prev_state, prev_path) = {
            let mut st = self.inner.lock().await;
            let rec = st
                .models
                .entry(model_id.to_string())
                .or_insert_with(|| ModelRecord {
                    model_id: model_id.to_string(),
                    state: NodeModelState::Absent,
                    artifact_sha256: None,
                    tokenizer_sha256: None,
                    template_sha256: None,
                    rollback_sha256: None,
                    artifact_path: None,
                    size_bytes: 0,
                    active_leases: HashSet::new(),
                    max_slots: 1,
                    verified_capacity_bytes: manifest.min_memory_bytes,
                    quarantined: false,
                    updated_at: Utc::now().to_rfc3339(),
                });
            let prev_state = rec.state.clone();
            let prev_path = rec.artifact_path.clone();
            if !matches!(prev_state, NodeModelState::Loaded) {
                rec.state = NodeModelState::Downloading;
                rec.updated_at = Utc::now().to_rfc3339();
            }
            (prev_state, prev_path)
        };

        let dl_res = self
            .download_with_resume_and_verify(&manifest, &dest, command_id, &mut emit_progress)
            .await;
        self.release_disk_reservation(model_id).await;
        if dl_res.is_err() {
            if !matches!(prev_state, NodeModelState::Loaded) {
                let mut st = self.inner.lock().await;
                if let Some(rec) = st.models.get_mut(model_id) {
                    rec.state = if prev_path.is_some() {
                        NodeModelState::OnDisk
                    } else {
                        prev_state
                    };
                    rec.updated_at = Utc::now().to_rfc3339();
                }
            }
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "download_failed".to_string(),
                retryable: true,
            });
        }

        if let Some(old_path) = prev_path.as_ref() {
            if old_path != &dest {
                let _ = fs::remove_file(old_path);
            }
        }

        let ready = {
            let mut st = self.inner.lock().await;
            let rec = st
                .models
                .entry(model_id.to_string())
                .or_insert_with(|| ModelRecord {
                    model_id: model_id.to_string(),
                    state: NodeModelState::OnDisk,
                    artifact_sha256: None,
                    tokenizer_sha256: None,
                    template_sha256: None,
                    rollback_sha256: None,
                    artifact_path: None,
                    size_bytes: 0,
                    active_leases: HashSet::new(),
                    max_slots: 1,
                    verified_capacity_bytes: manifest.min_memory_bytes,
                    quarantined: false,
                    updated_at: Utc::now().to_rfc3339(),
                });
            let is_loaded = matches!(prev_state, NodeModelState::Loaded)
                || matches!(rec.state, NodeModelState::Loaded);
            let is_quarantined = rec.quarantined || matches!(rec.state, NodeModelState::Failed);
            rec.rollback_sha256 = rec.artifact_sha256.clone();
            // Do not overwrite the active artifact digest for an already-Loaded model until
            // an explicit backend restart/reload replaces the in-memory weights.
            if !is_loaded {
                rec.artifact_sha256 = Some(manifest.artifact_sha256.as_str().to_string());
                rec.tokenizer_sha256 = Some(manifest.tokenizer_sha256.as_str().to_string());
                rec.template_sha256 = Some(manifest.template_sha256.as_str().to_string());
            }
            rec.artifact_path = Some(dest);
            rec.size_bytes = manifest.artifact_size_bytes;
            // Never clear quarantine on download completion.
            if is_quarantined {
                rec.state = NodeModelState::Failed;
            } else {
                rec.state = if is_loaded {
                    NodeModelState::Loaded
                } else {
                    NodeModelState::OnDisk
                };
            }
            rec.verified_capacity_bytes = manifest.min_memory_bytes;
            rec.updated_at = Utc::now().to_rfc3339();

            ModelReadyPayload {
                model_id: model_id.to_string(),
                command_id: command_id.to_string(),
                artifact_sha256: manifest.artifact_sha256.clone(),
                tokenizer_sha256: manifest.tokenizer_sha256.clone(),
                template_sha256: manifest.template_sha256.clone(),
                max_slots: rec.max_slots.max(1),
                verified_capacity_bytes: rec.verified_capacity_bytes,
            }
        };

        Ok(ready)
    }

    pub async fn handle_model_load<F>(
        &self,
        model_id: &str,
        catalog_version: &str,
        command_id: &str,
        backend_loaded: bool,
        backend_max_slots: u32,
        mut emit_progress: F,
    ) -> std::result::Result<ModelReadyPayload, ModelRejectPayload>
    where
        F: FnMut(ModelProgressPayload),
    {
        let (manifest, candidate_disk_path) = {
            let st = self.inner.lock().await;
            let cat_ok = st
                .catalog_version
                .as_deref()
                .map(|v| v == catalog_version)
                .unwrap_or(false);
            if !cat_ok {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "catalog_mismatch".to_string(),
                    retryable: false,
                });
            }
            let Some(manifest) = st.manifests.get(model_id).cloned() else {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "catalog_mismatch".to_string(),
                    retryable: false,
                });
            };
            let disk_path = st
                .models
                .get(model_id)
                .and_then(|r| r.artifact_path.as_ref().zip(r.artifact_sha256.as_ref()))
                .filter(|(p, sha)| {
                    *sha == manifest.artifact_sha256.as_str()
                        && fs::symlink_metadata(p)
                            .map(|m| !m.file_type().is_symlink() && m.is_file())
                            .unwrap_or(false)
                })
                .map(|(p, _)| p.clone());
            (manifest, disk_path)
        };

        let on_disk_ok = if let Some(path) = candidate_disk_path {
            let expected = manifest.artifact_sha256.as_str().to_string();
            verify_file_sha256(&path, &expected).await
        } else {
            false
        };

        if !on_disk_ok && !backend_loaded {
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "download_failed".to_string(),
                retryable: false,
            });
        }

        emit_progress(ModelProgressPayload {
            model_id: model_id.to_string(),
            command_id: command_id.to_string(),
            phase: "loading".to_string(),
            completed_bytes: manifest.artifact_size_bytes,
            total_bytes: manifest.artifact_size_bytes,
        });

        if !backend_loaded {
            return Err(ModelRejectPayload {
                model_id: model_id.to_string(),
                command_id: Some(command_id.to_string()),
                code: "unsupported_backend".to_string(),
                retryable: false,
            });
        }

        let mut st = self.inner.lock().await;
        if let Some(existing) = st.models.get(model_id) {
            if existing.quarantined || matches!(existing.state, NodeModelState::Failed) {
                return Err(ModelRejectPayload {
                    model_id: model_id.to_string(),
                    command_id: Some(command_id.to_string()),
                    code: "busy".to_string(),
                    retryable: false,
                });
            }
            if matches!(existing.state, NodeModelState::Loaded) {
                if let Some(active_sha) = existing.artifact_sha256.as_deref() {
                    if active_sha != manifest.artifact_sha256.as_str() {
                        return Err(ModelRejectPayload {
                            model_id: model_id.to_string(),
                            command_id: Some(command_id.to_string()),
                            code: "busy".to_string(),
                            retryable: false,
                        });
                    }
                }
            }
        }
        let rec = st
            .models
            .entry(model_id.to_string())
            .or_insert_with(|| ModelRecord {
                model_id: model_id.to_string(),
                state: NodeModelState::Loaded,
                artifact_sha256: Some(manifest.artifact_sha256.as_str().to_string()),
                tokenizer_sha256: Some(manifest.tokenizer_sha256.as_str().to_string()),
                template_sha256: Some(manifest.template_sha256.as_str().to_string()),
                rollback_sha256: None,
                artifact_path: None,
                size_bytes: 0,
                active_leases: HashSet::new(),
                max_slots: backend_max_slots.max(1),
                verified_capacity_bytes: manifest.min_memory_bytes,
                quarantined: false,
                updated_at: Utc::now().to_rfc3339(),
            });
        rec.artifact_sha256 = Some(manifest.artifact_sha256.as_str().to_string());
        rec.tokenizer_sha256 = Some(manifest.tokenizer_sha256.as_str().to_string());
        rec.template_sha256 = Some(manifest.template_sha256.as_str().to_string());
        rec.max_slots = backend_max_slots.max(1);
        rec.verified_capacity_bytes = manifest.min_memory_bytes;
        rec.state = NodeModelState::Loaded;
        rec.updated_at = Utc::now().to_rfc3339();

        Ok(ModelReadyPayload {
            model_id: model_id.to_string(),
            command_id: command_id.to_string(),
            artifact_sha256: manifest.artifact_sha256.clone(),
            tokenizer_sha256: manifest.tokenizer_sha256.clone(),
            template_sha256: manifest.template_sha256.clone(),
            max_slots: rec.max_slots.max(1),
            verified_capacity_bytes: rec.verified_capacity_bytes,
        })
    }

    async fn download_with_resume_and_verify<F>(
        &self,
        manifest: &CatalogManifest,
        dest: &Path,
        command_id: &str,
        emit_progress: &mut F,
    ) -> Result<()>
    where
        F: FnMut(ModelProgressPayload),
    {
        let part_path = dest.with_extension("gguf.part");
        let existing_len = match fs::symlink_metadata(&part_path) {
            Ok(meta) => {
                if meta.file_type().is_symlink() || !meta.is_file() {
                    bail!(
                        "partial artifact path {} must not be a symlink or non-regular file",
                        part_path.display()
                    );
                }
                meta.len()
            }
            Err(_) => 0,
        };

        // Manual redirect loop validating EVERY hop against SSRF / allowlist / DNS-pinning rules.
        let mut current_url = validate_download_url(&manifest.artifact_url, &self.policy)?;
        let mut resp = None;
        for _hop in 0..5 {
            let client = if self.proxy_url.is_none() {
                let addrs = resolve_and_validate_url(&current_url, &self.policy).await?;
                let host = current_url.host_str().unwrap_or_default();
                build_http_client_pinned(self.ca_cert.as_deref(), None, Some((host, &addrs)))?
            } else {
                build_http_client_pinned(self.ca_cert.as_deref(), self.proxy_url.as_deref(), None)?
            };
            let mut req = client.get(current_url.clone());
            if existing_len > 0 && existing_len < manifest.artifact_size_bytes {
                req = req.header(reqwest::header::RANGE, format!("bytes={}-", existing_len));
            }
            let r = tokio::time::timeout(Duration::from_secs(30), req.send())
                .await
                .map_err(|_| anyhow::anyhow!("artifact download HTTP connect timeout"))??;
            if r.status().is_redirection() {
                let loc = r
                    .headers()
                    .get(reqwest::header::LOCATION)
                    .and_then(|v| v.to_str().ok())
                    .ok_or_else(|| anyhow::anyhow!("redirect missing Location header"))?;
                let next = current_url.join(loc)?;
                current_url = validate_download_url(next.as_str(), &self.policy)?;
                continue;
            }
            resp = Some(r);
            break;
        }
        let resp = resp.ok_or_else(|| anyhow::anyhow!("too many redirects"))?;
        let status = resp.status();
        if status != StatusCode::OK && status != StatusCode::PARTIAL_CONTENT {
            bail!("artifact download HTTP {}", status);
        }

        let appending = if status == StatusCode::PARTIAL_CONTENT && existing_len > 0 {
            let cr = resp
                .headers()
                .get(reqwest::header::CONTENT_RANGE)
                .and_then(|v| v.to_str().ok())
                .ok_or_else(|| {
                    anyhow::anyhow!("HTTP 206 resume response missing Content-Range header")
                })?;
            validate_content_range_header(cr, existing_len, manifest.artifact_size_bytes)?;
            true
        } else {
            false
        };
        let (write_path, mut file) = if appending {
            let f = open_existing_part_nofollow(&part_path, existing_len)?;
            (part_path.clone(), f)
        } else {
            create_unique_temp_part(
                &self.model_dir,
                &manifest.model.id,
                manifest.artifact_sha256.as_str(),
            )?
        };
        let mut downloaded = if appending { existing_len } else { 0 };
        let mut last_emit = tokio::time::Instant::now() - Duration::from_secs(2);

        let mut stream = resp.bytes_stream();
        while let Some(chunk) = tokio::time::timeout(Duration::from_secs(60), stream.next())
            .await
            .map_err(|_| {
                let _ = fs::remove_file(&write_path);
                anyhow::anyhow!("artifact download chunk read timeout")
            })?
        {
            let data = chunk.inspect_err(|_| {
                let _ = fs::remove_file(&write_path);
            })?;
            downloaded = downloaded.saturating_add(data.len() as u64);
            if downloaded > manifest.artifact_size_bytes {
                drop(file);
                let _ = fs::remove_file(&write_path);
                bail!("downloaded bytes exceeded signed artifact_size_bytes");
            }
            if let Err(e) = file.write_all(&data) {
                drop(file);
                let _ = fs::remove_file(&write_path);
                return Err(e.into());
            }
            if last_emit.elapsed() >= Duration::from_secs(1) {
                last_emit = tokio::time::Instant::now();
                emit_progress(ModelProgressPayload {
                    model_id: manifest.model.id.clone(),
                    command_id: command_id.to_string(),
                    phase: "downloading".to_string(),
                    completed_bytes: downloaded,
                    total_bytes: manifest.artifact_size_bytes,
                });
            }
        }
        file.flush()?;
        file.sync_all()?;
        drop(file);

        emit_progress(ModelProgressPayload {
            model_id: manifest.model.id.clone(),
            command_id: command_id.to_string(),
            phase: "verifying".to_string(),
            completed_bytes: downloaded,
            total_bytes: manifest.artifact_size_bytes,
        });

        let mut f = tokio::fs::File::open(&write_path).await?;
        let meta = f.metadata().await?;
        if meta.len() != manifest.artifact_size_bytes {
            let _ = tokio::fs::remove_file(&write_path).await;
            bail!(
                "artifact size mismatch: got {} want {}",
                meta.len(),
                manifest.artifact_size_bytes
            );
        }
        let mut hasher = Sha256::new();
        let mut buf = vec![0u8; 64 * 1024];
        loop {
            let n = tokio::io::AsyncReadExt::read(&mut f, &mut buf).await?;
            if n == 0 {
                break;
            }
            hasher.update(&buf[..n]);
        }
        drop(f);
        let digest = hex::encode(hasher.finalize());
        if digest != manifest.artifact_sha256.as_str() {
            let _ = tokio::fs::remove_file(&write_path).await;
            bail!(
                "artifact SHA-256 tamper mismatch: got {} want {}",
                digest,
                manifest.artifact_sha256.as_str()
            );
        }
        fs::rename(&write_path, dest)?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use cordova_contracts::{ModelDefinition, Money};
    use ed25519_dalek::{Signer, SigningKey};
    use std::sync::atomic::{AtomicU64, Ordering};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    static TEST_DIR_SEQ: AtomicU64 = AtomicU64::new(1);

    fn unique_test_dir(prefix: &str) -> PathBuf {
        let n = TEST_DIR_SEQ.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!("{}-{}-{}", prefix, std::process::id(), n))
    }

    fn encode_base64_standard(bytes: &[u8]) -> String {
        const TABLE: &[u8; 64] =
            b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
        let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
        let mut i = 0;
        while i + 3 <= bytes.len() {
            let n =
                ((bytes[i] as u32) << 16) | ((bytes[i + 1] as u32) << 8) | (bytes[i + 2] as u32);
            out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
            out.push(TABLE[(n & 0x3f) as usize] as char);
            i += 3;
        }
        let rem = bytes.len() - i;
        if rem == 1 {
            let n = (bytes[i] as u32) << 16;
            out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
            out.push('=');
            out.push('=');
        } else if rem == 2 {
            let n = ((bytes[i] as u32) << 16) | ((bytes[i + 1] as u32) << 8);
            out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
            out.push('=');
        }
        out
    }

    fn sample_manifest(url: &str, data: &[u8], sk: &SigningKey) -> CatalogManifest {
        let mut h = Sha256::new();
        h.update(data);
        let sha = hex::encode(h.finalize());
        let tok_sha = "1".repeat(64);
        let tpl_sha = "2".repeat(64);
        let mut m = CatalogManifest {
            model: ModelDefinition {
                id: "cordova-chat-small-v1".into(),
                object: "model".into(),
                created: 0,
                owned_by: "cordova".into(),
                context_tokens: 8192,
                max_output_tokens: 2048,
                input_rate_piconero_per_million: Money::parse("10000000000").unwrap(),
                output_rate_piconero_per_million: Money::parse("20000000000").unwrap(),
                owner_share_bps: 8000,
                price_version: "00000000-0000-4000-8000-000000000001".into(),
            },
            artifact_url: url.into(),
            artifact_sha256: Hash::parse(&sha).unwrap(),
            artifact_size_bytes: data.len() as u64,
            tokenizer_sha256: Hash::parse(&tok_sha).unwrap(),
            template_sha256: Hash::parse(&tpl_sha).unwrap(),
            llama_commit: "5dbb191752a217f1269217fbaa3cb71b811da5d8".into(),
            add_bos: true,
            min_memory_bytes: 1024,
            memory_per_slot_bytes: 512,
            license_spdx: "Apache-2.0".into(),
            version: "v1".into(),
            signature: String::new(),
        };
        let msg = manifest_signing_message(&m);
        m.signature = encode_base64_standard(&sk.sign(&msg).to_bytes());
        m
    }

    #[test]
    fn test_ssrf_symlink_traversal_and_sig_tamper_rejected() {
        let sk = SigningKey::from_bytes(&[7u8; 32]);
        let vk = sk.verifying_key();
        let data = b"GGUF-weights";
        let mut m = sample_manifest("https://models.cordova.invalid/small.gguf", data, &sk);
        assert!(verify_manifest_signature(&m, &vk).is_ok());

        // Reject mutating any field including nested economic fields and min_memory_bytes
        m.artifact_size_bytes += 1;
        assert!(verify_manifest_signature(&m, &vk).is_err());
        m.artifact_size_bytes -= 1;
        m.min_memory_bytes += 1;
        assert!(verify_manifest_signature(&m, &vk).is_err());
        m.min_memory_bytes -= 1;
        m.model.owner_share_bps = 5000;
        assert!(verify_manifest_signature(&m, &vk).is_err());

        let prod_policy = DownloadPolicy {
            allowed_hosts: vec!["models.cordova.invalid".into()],
            allow_loopback_http_for_tests: false,
        };
        assert!(validate_download_url("file:///etc/passwd", &prod_policy).is_err());
        assert!(validate_download_url("https://127.0.0.1/m.gguf", &prod_policy).is_err());
        assert!(validate_download_url("https://169.254.169.254/latest", &prod_policy).is_err());
        assert!(validate_download_url("https://evil.example/m.gguf", &prod_policy).is_err());
        assert!(validate_download_url(
            "https://models.cordova.invalid/m.gguf",
            &DownloadPolicy::default()
        )
        .is_err());
        assert!(
            validate_download_url("https://models.cordova.invalid/m.gguf", &prod_policy).is_ok()
        );

        // SEC-H6: IPv4-mapped IPv6, 0.0.0.0/8, broadcast, and NAT64 prefixes blocked even if allowlisted
        let permissive_host_policy = DownloadPolicy {
            allowed_hosts: vec![],
            allow_loopback_http_for_tests: false,
        };
        assert!(permissive_host_policy.allowed_hosts.is_empty());
        assert!(is_forbidden_ip("::ffff:127.0.0.1".parse().unwrap()));
        assert!(is_forbidden_ip("::ffff:169.254.169.254".parse().unwrap()));
        assert!(is_forbidden_ip("0.1.2.3".parse().unwrap()));
        assert!(is_forbidden_ip("255.255.255.255".parse().unwrap()));
        assert!(is_forbidden_ip("64:ff9b::127.0.0.1".parse().unwrap()));
        assert!(is_forbidden_ip("64:ff9b:1::10.0.0.1".parse().unwrap()));
        assert!(validate_download_url(
            "https://[::ffff:127.0.0.1]/m.gguf",
            &DownloadPolicy {
                allowed_hosts: vec!["[::ffff:127.0.0.1]".into()],
                allow_loopback_http_for_tests: false,
            }
        )
        .is_err());

        let dir = unique_test_dir("cordova-mm-path");
        let sha = "a".repeat(64);
        assert!(safe_artifact_path(&dir, "../etc", &sha).is_err());
        #[cfg(unix)]
        {
            fs::create_dir_all(&dir).unwrap();
            let link_path = dir.join(format!("cordova-chat-small-v1-{sha}.gguf"));
            std::os::unix::fs::symlink("/etc/passwd", &link_path).unwrap();
            assert!(safe_artifact_path(&dir, "cordova-chat-small-v1", &sha).is_err());
        }
        let _ = fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn test_resumable_download_tamper_and_active_lease_eviction_guard() {
        let sk = SigningKey::from_bytes(&[9u8; 32]);
        let vk = sk.verifying_key();
        let dir = unique_test_dir("cordova-mm-dl");
        fs::create_dir_all(&dir).unwrap();

        let full_payload = b"PART1_0123456789_PART2_ABCDEFGHIJ";
        let part1_len = 16usize;

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut s, _)) = listener.accept().await else {
                    break;
                };
                let mut buf = [0u8; 4096];
                let n = s.read(&mut buf).await.unwrap_or(0);
                let req = String::from_utf8_lossy(&buf[..n]);
                if req.contains("GET /tampered.gguf") {
                    let body = b"CORRUPTED_BYTES_0123456789_XXXXXX";
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        body.len()
                    );
                    let _ = s.write_all(hdr.as_bytes()).await;
                    let _ = s.write_all(body).await;
                } else if req.contains("range: bytes=16-") || req.contains("Range: bytes=16-") {
                    let rem = &full_payload[part1_len..];
                    let hdr = format!(
                        "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes {}-{}/{}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        part1_len,
                        full_payload.len() - 1,
                        full_payload.len(),
                        rem.len()
                    );
                    let _ = s.write_all(hdr.as_bytes()).await;
                    let _ = s.write_all(rem).await;
                }
            }
        });

        let policy = DownloadPolicy {
            allowed_hosts: vec!["127.0.0.1".into()],
            allow_loopback_http_for_tests: true,
        };
        let mm = ModelManager::new(dir.clone(), 40, Some(vk), policy.clone(), None, None);

        // Pre-seed partial file so download tests HTTP 206 resume path
        let good_url = format!("http://{}/good.gguf", addr);
        let good_manifest = sample_manifest(&good_url, full_payload, &sk);
        let cat_ver = "00000000-0000-4000-8000-000000000001";
        let part_file = dir.join(format!(
            "cordova-chat-small-v1-{}.gguf.part",
            good_manifest.artifact_sha256.as_str()
        ));
        fs::write(&part_file, &full_payload[..part1_len]).unwrap();

        mm.apply_catalog_snapshot(cat_ver, vec![good_manifest.clone()])
            .await
            .unwrap();
        let (_acc, _ready) = mm
            .handle_model_download("cordova-chat-small-v1", cat_ver, "cmd-1", |_| {})
            .await
            .unwrap();
        assert_eq!(
            mm.query_model_state("cordova-chat-small-v1").await.state,
            "on_disk"
        );
        let ready = mm
            .handle_model_load(
                "cordova-chat-small-v1",
                cat_ver,
                "cmd-load-1",
                true,
                1,
                |_| {},
            )
            .await
            .unwrap();
        assert_eq!(ready.artifact_sha256, good_manifest.artifact_sha256);

        // Restart scan picks up existing GGUF artifact on disk and tracks budget across restarts
        let mm_restarted = ModelManager::new(dir.clone(), 40, Some(vk), policy.clone(), None, None);
        assert_eq!(
            mm_restarted
                .query_model_state("cordova-chat-small-v1")
                .await
                .state,
            "on_disk"
        );
        let restart_ev = mm_restarted.ensure_disk_budget("other-model", 20).await;
        assert!(restart_ev.is_ok());

        // Active lease protects model from eviction even when disk budget would be tight
        mm.acquire_lease("cordova-chat-small-v1", "lease-active")
            .await
            .unwrap();
        let ev_err = mm.ensure_disk_budget("other-model", 20).await.unwrap_err();
        assert!(ev_err.to_string().contains("disk_full"));
        mm.release_lease("cordova-chat-small-v1", "lease-active")
            .await;
        assert!(mm.ensure_disk_budget("other-model", 20).await.is_ok());

        // Tampered download must be rejected and partial deleted
        let bad_url = format!("http://{}/tampered.gguf", addr);
        let bad_manifest = sample_manifest(&bad_url, full_payload, &sk);
        let cat2 = "00000000-0000-4000-8000-000000000002";
        mm.apply_catalog_snapshot(cat2, vec![bad_manifest])
            .await
            .unwrap();
        let rej = mm
            .handle_model_download("cordova-chat-small-v1", cat2, "cmd-2", |_| {})
            .await
            .unwrap_err();
        assert_eq!(rej.code, "download_failed");

        srv.abort();
        let _ = fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn test_unsigned_catalog_invalid_version_and_dns_ssrf_rejected() {
        let sk = SigningKey::from_bytes(&[11u8; 32]);
        let dir = unique_test_dir("cordova-mm-sec");
        fs::create_dir_all(&dir).unwrap();
        let m = sample_manifest("https://models.cordova.invalid/small.gguf", b"data", &sk);
        let prod_policy = DownloadPolicy {
            allowed_hosts: vec!["models.cordova.invalid".into()],
            allow_loopback_http_for_tests: false,
        };
        let mm_unsigned =
            ModelManager::new(dir.clone(), 1024, None, prod_policy.clone(), None, None);
        assert!(mm_unsigned
            .apply_catalog_snapshot("00000000-0000-4000-8000-000000000001", vec![m.clone()])
            .await
            .is_err());

        let vk = sk.verifying_key();
        let mm_signed =
            ModelManager::new(dir.clone(), 1024, Some(vk), prod_policy.clone(), None, None);
        assert!(mm_signed
            .apply_catalog_snapshot("not-a-uuid", vec![m])
            .await
            .is_err());

        let local_url = Url::parse("https://localhost/m.gguf").unwrap();
        assert!(resolve_and_validate_url(&local_url, &prod_policy)
            .await
            .is_err());

        let _ = fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn test_go_server_catalog_snapshot_fixture_compat() {
        const FIXTURE: &str =
            include_str!("../../../../server/internal/ws/testdata/catalog_snapshot_signed.json");
        const PUBKEY_HEX: &str = "ea4a6c63e29c520abef5507b132ec5f9954776aebebe7b92421eea691446d22c";

        let vk = parse_catalog_verifying_key(PUBKEY_HEX).expect("parse Go Ed25519 pubkey");
        let env: cordova_contracts::WsEnvelope =
            cordova_contracts::parse_strict_json_no_dups(FIXTURE)
                .expect("strict decode Go WsEnvelope");
        assert_eq!(env.v, 1);
        assert_eq!(env.msg_type, "catalog.snapshot");
        assert!(env.error.is_none());
        assert!(env.session_id.is_some());

        let payload_raw = serde_json::to_string(&env.payload).unwrap();
        let snap: cordova_contracts::CatalogSnapshotPayload =
            cordova_contracts::parse_strict_json_no_dups(&payload_raw)
                .expect("strict decode Go CatalogSnapshotPayload");
        assert_eq!(snap.version, "11111111-1111-4111-8111-111111111111");
        assert_eq!(snap.models.len(), 1);

        verify_manifest_signature(&snap.models[0], &vk)
            .expect("verify Go canonical JSON Ed25519 signature");

        let mut tampered = snap.models[0].clone();
        tampered.model.owner_share_bps = 5000;
        assert!(verify_manifest_signature(&tampered, &vk).is_err());

        let dir = unique_test_dir("cordova-mm-go-fixture");
        fs::create_dir_all(&dir).unwrap();
        let prod_policy = DownloadPolicy {
            allowed_hosts: vec!["models.cordova.invalid".into()],
            allow_loopback_http_for_tests: false,
        };
        let mm = ModelManager::new(dir.clone(), 1024, Some(vk), prod_policy.clone(), None, None);
        mm.apply_catalog_snapshot(&snap.version, snap.models)
            .await
            .expect("apply Go catalog.snapshot");
        assert!(
            mm.has_matching_catalog_manifest("cordova-chat-small-v1", &snap.version)
                .await
        );

        // Empty models snapshot (default server when CATALOG_MANIFESTS_FILE is unset) also applies cleanly.
        let empty_snap: cordova_contracts::CatalogSnapshotPayload =
            cordova_contracts::parse_strict_json_no_dups(
                r#"{"version":"11111111-1111-4111-8111-111111111111","models":[]}"#,
            )
            .expect("strict decode empty CatalogSnapshotPayload");
        let mm_empty = ModelManager::new(dir.clone(), 1024, Some(vk), prod_policy, None, None);
        mm_empty
            .apply_catalog_snapshot(&empty_snap.version, empty_snap.models)
            .await
            .expect("apply empty catalog.snapshot");

        let _ = fs::remove_dir_all(dir);
    }

    #[test]
    fn test_bounded_seen_set_evicts_oldest_and_ignores_duplicates() {
        let mut seen = BoundedSeenSet::new(3);
        assert!(seen.insert("cmd-1".into()));
        assert!(seen.insert("cmd-2".into()));
        assert!(seen.insert("cmd-3".into()));
        // Duplicate insert must not evict an existing entry.
        assert!(!seen.insert("cmd-1".into()));
        assert!(seen.contains("cmd-1"));
        assert!(seen.contains("cmd-2"));
        assert!(seen.contains("cmd-3"));

        // Overflow evicts the oldest entry (cmd-1).
        assert!(seen.insert("cmd-4".into()));
        assert!(!seen.contains("cmd-1"));
        assert!(seen.contains("cmd-2"));
        assert!(seen.contains("cmd-3"));
        assert!(seen.contains("cmd-4"));

        // Re-inserting evicted entry succeeds and evicts cmd-2.
        assert!(seen.insert("cmd-1".into()));
        assert!(seen.contains("cmd-1"));
        assert!(!seen.contains("cmd-2"));
        assert!(seen.contains("cmd-3"));
        assert!(seen.contains("cmd-4"));
    }

    #[tokio::test]
    async fn test_manager_seen_commands_evicts_oldest_on_overflow() {
        let dir = unique_test_dir("cordova-mm-seen-bound");
        fs::create_dir_all(&dir).unwrap();
        let sk = SigningKey::from_bytes(&[7u8; 32]);
        let vk = sk.verifying_key();
        let cat_ver = "22222222-2222-4222-8222-222222222222";
        let m = sample_manifest("https://models.cordova.invalid/test.gguf", b"stub", &sk);
        let model_id = m.model.id.clone();

        let mm = ModelManager::new(
            dir.clone(),
            1024,
            Some(vk),
            DownloadPolicy {
                allowed_hosts: vec!["models.cordova.invalid".into()],
                allow_loopback_http_for_tests: false,
            },
            None,
            None,
        );
        mm.apply_catalog_snapshot(cat_ver, vec![m])
            .await
            .expect("apply signed catalog");

        for i in 0..MAX_SEEN_COMMANDS {
            let cid = format!("cmd-{i}");
            assert!(
                mm.validate_and_begin_command(&model_id, cat_ver, &cid, "download")
                    .await
                    .is_ok(),
                "command {cid} should be accepted"
            );
        }
        // Duplicate of cmd-0 is rejected before overflow.
        let dup_err = mm
            .validate_and_begin_command(&model_id, cat_ver, "cmd-0", "download")
            .await
            .expect_err("cmd-0 should be deduplicated");
        assert_eq!(dup_err.code, "busy");

        // Next unique command evicts cmd-0.
        mm.validate_and_begin_command(&model_id, cat_ver, "cmd-overflow", "download")
            .await
            .expect("overflow command should succeed");
        // cmd-1 is still deduplicated; cmd-0 has been evicted and is accepted again.
        let still_seen = mm
            .validate_and_begin_command(&model_id, cat_ver, "cmd-1", "download")
            .await
            .expect_err("cmd-1 should still be deduplicated");
        assert_eq!(still_seen.code, "busy");
        mm.validate_and_begin_command(&model_id, cat_ver, "cmd-0", "download")
            .await
            .expect("evicted cmd-0 should be accepted again");

        let _ = fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn test_quarantine_model_sets_failed_and_zero_max_slots() {
        let dir = unique_test_dir("cordova-mm-quar");
        let mm = ModelManager::new(
            dir.clone(),
            DEFAULT_MAX_DISK_BYTES,
            None,
            DownloadPolicy::default(),
            None,
            None,
        );
        mm.register_backend_model("cordova-chat-small-v1", 4).await;
        let q_before = mm.query_model_state("cordova-chat-small-v1").await;
        assert_eq!(q_before.state, "loaded");
        assert_eq!(q_before.max_slots, 4);

        mm.quarantine_model("cordova-chat-small-v1").await;
        let q_after = mm.query_model_state("cordova-chat-small-v1").await;
        assert_eq!(q_after.state, "absent");
        assert_eq!(q_after.max_slots, 0);
        assert_eq!(q_after.reason_code.as_deref(), Some("quarantined"));

        let listed = mm.list_node_models().await;
        let rec = listed
            .iter()
            .find(|m| m.model_id == "cordova-chat-small-v1")
            .unwrap();
        assert_eq!(rec.state, NodeModelState::Failed);
        let _ = fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn test_download_reserves_budget_preserves_loaded_and_deletes_superseded() {
        let dir = unique_test_dir("cordova-mm-update");
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();

        let payload_v1 = b"old-gguf-bytes-0001".to_vec();
        let payload_v2 = b"new-gguf-bytes-0002-longer".to_vec();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let p2 = payload_v2.clone();
        let srv = tokio::spawn(async move {
            while let Ok((mut s, _)) = listener.accept().await {
                let data = p2.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 2048];
                    let _ = s.read(&mut buf).await;
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        data.len()
                    );
                    let _ = s.write_all(hdr.as_bytes()).await;
                    let _ = s.write_all(&data).await;
                });
            }
        });

        let sk = SigningKey::from_bytes(&[7u8; 32]);
        let vk = sk.verifying_key();
        let url_v2 = format!("http://{addr}/model-v2.gguf");
        let m_v2 = sample_manifest(&url_v2, &payload_v2, &sk);
        let old_sha = hex::encode(Sha256::digest(&payload_v1));
        let old_path = dir.join(format!("cordova-chat-small-v1-{old_sha}.gguf"));
        fs::write(&old_path, &payload_v1).unwrap();

        let mm = ModelManager::new(
            dir.clone(),
            payload_v1.len() as u64 + payload_v2.len() as u64 + 10,
            Some(vk),
            DownloadPolicy {
                allowed_hosts: vec!["127.0.0.1".into()],
                allow_loopback_http_for_tests: true,
            },
            None,
            None,
        );
        // Simulate an active Loaded model with an active lease pointing at old_path.
        mm.register_backend_model("cordova-chat-small-v1", 2).await;
        {
            let mut st = mm.inner.lock().await;
            let rec = st.models.get_mut("cordova-chat-small-v1").unwrap();
            rec.state = NodeModelState::Loaded;
            rec.artifact_path = Some(old_path.clone());
            rec.artifact_sha256 = Some(old_sha);
            rec.size_bytes = payload_v1.len() as u64;
        }
        mm.acquire_lease("cordova-chat-small-v1", "lease-active-1")
            .await
            .unwrap();
        // In-flight reservation for another model blocks over-committing disk budget
        // without evicting the leased model.
        mm.reserve_disk_budget("other-model", None, payload_v2.len() as u64 + 5)
            .await
            .unwrap();
        assert!(mm
            .ensure_disk_budget("third-model", payload_v2.len() as u64)
            .await
            .is_err());
        mm.release_disk_reservation("other-model").await;

        let cat_ver = "00000000-0000-4000-8000-000000000099";
        mm.apply_catalog_snapshot(cat_ver, vec![m_v2])
            .await
            .unwrap();
        let (_accepted, ready) = mm
            .handle_model_download("cordova-chat-small-v1", cat_ver, "cmd-upd-1", |_| {})
            .await
            .expect("update download should succeed");
        assert_eq!(ready.model_id, "cordova-chat-small-v1");
        assert!(!old_path.exists(), "superseded .gguf file must be deleted");
        assert_eq!(
            mm.query_model_state("cordova-chat-small-v1").await.state,
            "loaded",
            "Loaded state must be preserved during update"
        );

        srv.abort();
        let _ = fs::remove_dir_all(dir);
    }

    #[test]
    fn test_ipv6_site_local_6to4_and_content_range_validation() {
        assert!(is_forbidden_ip("fec0::1".parse().unwrap()));
        assert!(is_forbidden_ip("2002:7f00:0001::1".parse().unwrap()));
        assert!(is_forbidden_ip("2002:c0a8:0101::1".parse().unwrap()));
        assert!(!is_forbidden_ip("2606:4700:4700::1111".parse().unwrap()));

        assert!(validate_content_range_header("bytes 10-99/100", 10, 100).is_ok());
        assert!(validate_content_range_header("bytes 0-99/100", 10, 100).is_err());
        assert!(validate_content_range_header("bytes 10-99/101", 10, 100).is_err());
        assert!(validate_content_range_header("bytes 10-100/100", 10, 100).is_err());
        assert!(validate_content_range_header("items 10-99/100", 10, 100).is_err());
    }

    #[tokio::test]
    async fn rust_h2_download_and_load_preserve_quarantine_and_active_sha() {
        let dir = unique_test_dir("cordova-mm-rust-h2");
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();

        let payload_v1 = b"active-v1-weights-0001".to_vec();
        let payload_v2 = b"updated-v2-weights-0002".to_vec();
        let old_sha = hex::encode(Sha256::digest(&payload_v1));
        let new_sha = hex::encode(Sha256::digest(&payload_v2));
        let old_path = dir.join(format!("cordova-chat-small-v1-{old_sha}.gguf"));
        fs::write(&old_path, &payload_v1).unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let p2 = payload_v2.clone();
        let srv = tokio::spawn(async move {
            while let Ok((mut s, _)) = listener.accept().await {
                let data = p2.clone();
                tokio::spawn(async move {
                    let mut buf = [0u8; 2048];
                    let _ = s.read(&mut buf).await;
                    let hdr = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        data.len()
                    );
                    let _ = s.write_all(hdr.as_bytes()).await;
                    let _ = s.write_all(&data).await;
                });
            }
        });

        let sk = SigningKey::from_bytes(&[13u8; 32]);
        let vk = sk.verifying_key();
        let url_v2 = format!("http://{addr}/model-v2.gguf");
        let m_v2 = sample_manifest(&url_v2, &payload_v2, &sk);
        let cat_ver = "00000000-0000-4000-8000-000000000201";

        let mm = ModelManager::new(
            dir.clone(),
            1024,
            Some(vk),
            DownloadPolicy {
                allowed_hosts: vec!["127.0.0.1".into()],
                allow_loopback_http_for_tests: true,
            },
            None,
            None,
        );
        mm.apply_catalog_snapshot(cat_ver, vec![m_v2])
            .await
            .unwrap();

        // 1. Already-Loaded model must NOT have its active artifact_sha256 overwritten on download,
        // and handle_model_load with a mismatched manifest SHA must reject with "busy".
        mm.register_backend_model("cordova-chat-small-v1", 2).await;
        {
            let mut st = mm.inner.lock().await;
            let rec = st.models.get_mut("cordova-chat-small-v1").unwrap();
            rec.state = NodeModelState::Loaded;
            rec.artifact_sha256 = Some(old_sha.clone());
            rec.artifact_path = Some(old_path.clone());
            rec.size_bytes = payload_v1.len() as u64;
        }

        let _ready = mm
            .handle_model_download_after_accept(
                "cordova-chat-small-v1",
                cat_ver,
                "cmd-h2-dl-1",
                |_| {},
            )
            .await
            .expect("download should succeed");
        let state_after_dl = mm.query_model_state("cordova-chat-small-v1").await;
        assert_eq!(state_after_dl.state, "loaded");
        assert_eq!(
            state_after_dl.artifact_sha256.as_ref().map(|h| h.as_str()),
            Some(old_sha.as_str()),
            "active artifact_sha256 must not be overwritten before reload"
        );
        assert_ne!(old_sha, new_sha);

        let load_mismatch = mm
            .handle_model_load(
                "cordova-chat-small-v1",
                cat_ver,
                "cmd-h2-ld-1",
                true,
                2,
                |_| {},
            )
            .await
            .expect_err("model.load with mismatched SHA on Loaded model must reject");
        assert_eq!(load_mismatch.code, "busy");
        assert!(!load_mismatch.retryable);

        // 2. Quarantined model must stay quarantined on BOTH download and load.
        mm.quarantine_model("cordova-chat-small-v1").await;
        let _ready2 = mm
            .handle_model_download_after_accept(
                "cordova-chat-small-v1",
                cat_ver,
                "cmd-h2-dl-2",
                |_| {},
            )
            .await
            .expect("download after quarantine still verifies bytes on disk");
        let q_after_dl = mm.query_model_state("cordova-chat-small-v1").await;
        assert_eq!(q_after_dl.reason_code.as_deref(), Some("quarantined"));
        assert_eq!(q_after_dl.max_slots, 0);

        let load_quar = mm
            .handle_model_load(
                "cordova-chat-small-v1",
                cat_ver,
                "cmd-h2-ld-2",
                true,
                2,
                |_| {},
            )
            .await
            .expect_err("model.load must reject while quarantined");
        assert_eq!(load_quar.code, "busy");
        assert!(!load_quar.retryable);

        srv.abort();
        let _ = fs::remove_dir_all(dir);
    }

    #[test]
    fn rust_h3_unique_temp_part_and_open_existing_nofollow() {
        let dir = unique_test_dir("cordova-mm-rust-h3");
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();

        let sha = "b".repeat(64);
        let (p1, mut f1) = create_unique_temp_part(&dir, "cordova-chat-small-v1", &sha).unwrap();
        let (p2, f2) = create_unique_temp_part(&dir, "cordova-chat-small-v1", &sha).unwrap();
        assert_ne!(p1, p2, "unique temp part files must never collide");
        drop(f2);
        f1.write_all(b"0123456789").unwrap();
        f1.flush().unwrap();
        drop(f1);

        // open_existing_part_nofollow refuses missing file (no create) and size mismatch.
        let missing = dir.join("missing.gguf.part");
        assert!(open_existing_part_nofollow(&missing, 0).is_err());
        assert!(!missing.exists());
        assert!(open_existing_part_nofollow(&p1, 99).is_err());
        let mut f_ok = open_existing_part_nofollow(&p1, 10).unwrap();
        f_ok.write_all(b"abcdef").unwrap();
        drop(f_ok);
        assert_eq!(fs::read(&p1).unwrap(), b"0123456789abcdef");

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&p1).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600, "temp part file must be created with 0600 mode");

            let link = dir.join("evil.gguf.part");
            std::os::unix::fs::symlink(&p1, &link).unwrap();
            assert!(
                open_existing_part_nofollow(&link, 16).is_err(),
                "O_NOFOLLOW must reject symlink target on resume"
            );
        }

        let _ = fs::remove_dir_all(dir);
    }
}
