#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use rand::RngCore;
use serde::{Deserialize, Serialize};
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};
use url::Url;

pub const DEFAULT_MAX_DISK_GIB: u64 = 20;
pub const DEFAULT_MAX_CONCURRENCY: u32 = 1;

#[derive(Clone, Serialize, Deserialize)]
pub struct NodeConfig {
    pub server_origin: String,
    pub node_id: String,
    pub node_secret: String,
    pub install_salt: String,
}

impl fmt::Debug for NodeConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("NodeConfig")
            .field("server_origin", &self.server_origin)
            .field("node_id", &self.node_id)
            .field("node_secret", &"[REDACTED]")
            .field("install_salt", &self.install_salt)
            .finish()
    }
}

#[derive(Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct NodeSettings {
    #[serde(default)]
    pub model_dir: Option<PathBuf>,
    #[serde(default = "default_disk_gib")]
    pub max_disk_gib: u64,
    #[serde(default = "default_concurrency")]
    pub max_concurrency: u32,
    #[serde(default)]
    pub proxy_url: Option<String>,
    #[serde(default = "default_log_level")]
    pub log_level: String,
}

impl fmt::Debug for NodeSettings {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("NodeSettings")
            .field("model_dir", &self.model_dir)
            .field("max_disk_gib", &self.max_disk_gib)
            .field("max_concurrency", &self.max_concurrency)
            .field(
                "proxy_url",
                &self.proxy_url.as_deref().map(redact_proxy_url),
            )
            .field("log_level", &self.log_level)
            .finish()
    }
}

fn default_disk_gib() -> u64 {
    DEFAULT_MAX_DISK_GIB
}

fn default_concurrency() -> u32 {
    DEFAULT_MAX_CONCURRENCY
}

fn default_log_level() -> String {
    "info".to_string()
}

impl Default for NodeSettings {
    fn default() -> Self {
        Self {
            model_dir: None,
            max_disk_gib: DEFAULT_MAX_DISK_GIB,
            max_concurrency: DEFAULT_MAX_CONCURRENCY,
            proxy_url: None,
            log_level: default_log_level(),
        }
    }
}

#[derive(Clone, Serialize, Deserialize)]
struct PersistedConfig {
    pub server_origin: String,
    pub node_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub node_secret: String,
    pub install_salt: String,
    #[serde(default)]
    pub secret_in_keyring: bool,
    #[serde(default)]
    pub settings: NodeSettings,
}

pub fn resolve_config_path_with_env<F>(os: &str, mut get_env: F) -> PathBuf
where
    F: FnMut(&str) -> Option<String>,
{
    if let Some(p) = get_env("CORDOVA_NODE_CONFIG").filter(|s| !s.trim().is_empty()) {
        return PathBuf::from(p);
    }
    match os {
        "windows" => {
            if let Some(appdata) = get_env("APPDATA").filter(|s| !s.trim().is_empty()) {
                return PathBuf::from(appdata).join("cordova").join("config.json");
            }
            if let Some(profile) = get_env("USERPROFILE").filter(|s| !s.trim().is_empty()) {
                return PathBuf::from(profile)
                    .join("AppData")
                    .join("Roaming")
                    .join("cordova")
                    .join("config.json");
            }
            PathBuf::from("cordova-config.json")
        }
        "macos" => {
            let home = get_env("HOME").unwrap_or_else(|| ".".to_string());
            PathBuf::from(home)
                .join("Library")
                .join("Application Support")
                .join("cordova")
                .join("config.json")
        }
        _ => {
            if let Some(xdg) = get_env("XDG_CONFIG_HOME").filter(|s| !s.trim().is_empty()) {
                return PathBuf::from(xdg).join("cordova-node").join("config.json");
            }
            let home = get_env("HOME").unwrap_or_else(|| ".".to_string());
            PathBuf::from(home)
                .join(".config")
                .join("cordova-node")
                .join("config.json")
        }
    }
}

pub fn default_config_path() -> PathBuf {
    resolve_config_path_with_env(std::env::consts::OS, |k| std::env::var(k).ok())
}

pub fn resolve_model_dir_with_env<F>(os: &str, mut get_env: F) -> PathBuf
where
    F: FnMut(&str) -> Option<String>,
{
    if let Some(p) = get_env("CORDOVA_MODEL_DIR").filter(|s| !s.trim().is_empty()) {
        return PathBuf::from(p);
    }
    if os == "windows" {
        if let Some(local) = get_env("LOCALAPPDATA").filter(|s| !s.trim().is_empty()) {
            return PathBuf::from(local).join("cordova-node").join("models");
        }
        if let Some(profile) = get_env("USERPROFILE").filter(|s| !s.trim().is_empty()) {
            return PathBuf::from(profile)
                .join("AppData")
                .join("Local")
                .join("cordova-node")
                .join("models");
        }
    }
    let home = get_env("HOME").unwrap_or_else(|| ".".to_string());
    PathBuf::from(home).join(".cache/cordova-node/models")
}

pub fn default_model_dir() -> PathBuf {
    resolve_model_dir_with_env(std::env::consts::OS, |k| std::env::var(k).ok())
}

pub fn settings_path_for(cfg_path: &Path) -> PathBuf {
    cfg_path.with_file_name("settings.json")
}

pub fn load_settings(cfg_path: &Path) -> NodeSettings {
    if let Ok(raw) = fs::read_to_string(cfg_path) {
        if let Ok(p) = serde_json::from_str::<PersistedConfig>(&raw) {
            return p.settings;
        }
    }
    let sp = settings_path_for(cfg_path);
    if let Ok(raw) = fs::read_to_string(&sp) {
        if let Ok(s) = serde_json::from_str::<NodeSettings>(&raw) {
            return s;
        }
    }
    NodeSettings::default()
}

pub fn save_settings(cfg_path: &Path, settings: &NodeSettings) -> Result<()> {
    if let Some(parent) = cfg_path.parent() {
        fs::create_dir_all(parent)?;
    }
    let settings_file = settings_path_for(cfg_path);
    write_restricted_file(&settings_file, &serde_json::to_string_pretty(settings)?)?;

    if cfg_path.exists() {
        if let Ok(raw) = fs::read_to_string(cfg_path) {
            if let Ok(mut persisted) = serde_json::from_str::<PersistedConfig>(&raw) {
                persisted.settings = settings.clone();
                write_restricted_file(cfg_path, &serde_json::to_string_pretty(&persisted)?)?;
            }
        }
    }
    Ok(())
}

fn keyring_entry(account: &str) -> Result<keyring::Entry> {
    keyring::Entry::new("cordova-node", account).map_err(|e| anyhow::anyhow!("keyring init: {e}"))
}

fn should_force_file_fallback() -> bool {
    matches!(
        std::env::var("CORDOVA_FORCE_FILE_CREDENTIALS").as_deref(),
        Ok("1" | "true")
    )
}

#[cfg(windows)]
fn resolve_windows_acl_grantee() -> Result<String> {
    // Prefer exact user SID via `whoami /user /fo csv /nh` (works for local, domain, and AAD accounts).
    if let Ok(out) = std::process::Command::new("whoami")
        .args(["/user", "/fo", "csv", "/nh"])
        .output()
    {
        if out.status.success() {
            let line = String::from_utf8_lossy(&out.stdout);
            if let Some(sid_field) = line.trim().split(',').nth(1) {
                let sid = sid_field.trim().trim_matches('"');
                if sid.starts_with("S-1-")
                    && sid.bytes().all(|b| matches!(b, b'S' | b'0'..=b'9' | b'-'))
                {
                    return Ok(format!("*{sid}"));
                }
            }
        }
    }
    let user = std::env::var("USERNAME")
        .map_err(|_| anyhow::anyhow!("unable to determine Windows user for ACL restriction"))?;
    let user = user.trim();
    if user.is_empty() {
        bail!("USERNAME is empty; refusing to write secret file without ACL restriction");
    }
    if let Ok(domain) = std::env::var("USERDOMAIN") {
        let domain = domain.trim();
        if !domain.is_empty() {
            return Ok(format!("{domain}\\{user}"));
        }
    }
    Ok(user.to_string())
}

#[cfg(windows)]
fn apply_windows_owner_only_acl(target: &Path, is_dir: bool) -> Result<()> {
    let grantee = resolve_windows_acl_grantee()?;
    let perm = if is_dir {
        format!("{grantee}:(OI)(CI)(F)")
    } else {
        format!("{grantee}:(F)")
    };
    let out = std::process::Command::new("icacls")
        .arg(target)
        .arg("/inheritance:r")
        .arg("/grant:r")
        .arg(&perm)
        .output()
        .with_context(|| format!("running icacls on {}", target.display()))?;
    if !out.status.success() {
        let stderr = String::from_utf8_lossy(&out.stderr);
        bail!(
            "icacls failed for {} (status {}): {}",
            target.display(),
            out.status,
            stderr.trim()
        );
    }
    Ok(())
}

fn write_restricted_file(path: &Path, contents: &str) -> Result<()> {
    if let Some(parent) = path.parent() {
        #[cfg(windows)]
        let parent_existed = parent.exists();
        fs::create_dir_all(parent)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(parent, fs::Permissions::from_mode(0o700));
        }
        #[cfg(windows)]
        {
            if !parent_existed && parent != std::env::temp_dir().as_path() {
                apply_windows_owner_only_acl(parent, true)?;
            }
        }
    }
    let mut rand_bytes = [0u8; 8];
    rand::thread_rng().fill_bytes(&mut rand_bytes);
    let base = path
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("cordova");
    let tmp = path.with_file_name(format!(".{}.tmp-{}", base, hex::encode(rand_bytes)));
    {
        use std::io::Write;
        let mut opts = fs::OpenOptions::new();
        opts.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut f = opts.open(&tmp)?;
        #[cfg(windows)]
        {
            // Restrict ACL BEFORE writing any secret bytes to disk; fail closed if icacls fails.
            if let Err(e) = apply_windows_owner_only_acl(&tmp, false) {
                drop(f);
                let _ = fs::remove_file(&tmp);
                return Err(e);
            }
        }
        f.write_all(contents.as_bytes())?;
        f.sync_all()?;
    }
    if let Err(e) = fs::rename(&tmp, path) {
        let _ = fs::remove_file(&tmp);
        return Err(e.into());
    }
    Ok(())
}

pub fn save_config_with_keyring(
    path: &Path,
    cfg: &NodeConfig,
    allow_keyring: bool,
) -> Result<bool> {
    let existing_settings = load_settings(path);
    let mut secret_in_keyring = false;
    let mut stored_secret = cfg.node_secret.clone();

    if allow_keyring && !should_force_file_fallback() {
        match keyring_entry(&format!("node-secret:{}", cfg.node_id)).and_then(|e| {
            e.set_password(&cfg.node_secret)
                .map_err(|er| anyhow::anyhow!("{er}"))
        }) {
            Ok(()) => {
                secret_in_keyring = true;
                stored_secret.clear();
            }
            Err(e) => {
                eprintln!(
                    "WARNING: OS credential store unavailable ({e}); falling back to 0600 config file at {}",
                    path.display()
                );
            }
        }
    }

    let persisted = PersistedConfig {
        server_origin: cfg.server_origin.clone(),
        node_id: cfg.node_id.clone(),
        node_secret: stored_secret,
        install_salt: cfg.install_salt.clone(),
        secret_in_keyring,
        settings: existing_settings,
    };
    let data = serde_json::to_string_pretty(&persisted)?;
    write_restricted_file(path, &data)?;
    Ok(secret_in_keyring)
}

pub fn save_config(path: &Path, cfg: &NodeConfig) -> Result<()> {
    let _ = save_config_with_keyring(path, cfg, true)?;
    Ok(())
}

pub fn load_config(path: &Path) -> Result<NodeConfig> {
    let raw = fs::read_to_string(path).with_context(|| format!("reading {}", path.display()))?;
    let persisted: PersistedConfig = serde_json::from_str(&raw)?;
    let secret = if persisted.secret_in_keyring && persisted.node_secret.is_empty() {
        let entry = keyring_entry(&format!("node-secret:{}", persisted.node_id))?;
        entry.get_password().with_context(|| {
            format!(
                "OS credential store denied or missing secret for node {} (re-enroll with `cordova-node login`)",
                persisted.node_id
            )
        })?
    } else {
        persisted.node_secret
    };
    if secret.trim().is_empty() {
        bail!(
            "node_secret missing from credential store for node {}",
            persisted.node_id
        );
    }
    Ok(NodeConfig {
        server_origin: persisted.server_origin,
        node_id: persisted.node_id,
        node_secret: secret,
        install_salt: persisted.install_salt,
    })
}

pub fn proxy_password_key(raw_proxy_url: &str) -> Option<String> {
    let parsed = Url::parse(raw_proxy_url.trim()).ok()?;
    let host = parsed.host_str()?;
    let port = parsed.port()?;
    Some(format!("{host}:{port}"))
}

pub fn delete_proxy_password(proxy_key: &str, cfg_path: &Path) {
    if !should_force_file_fallback() {
        if let Ok(entry) = keyring_entry(&format!("proxy-pass:{proxy_key}")) {
            let _ = entry.delete_credential();
        }
    }
    let fallback = cfg_path.with_file_name("proxy-auth.json");
    if let Ok(raw) = fs::read_to_string(&fallback) {
        if let Ok(mut map) =
            serde_json::from_str::<std::collections::BTreeMap<String, String>>(&raw)
        {
            if map.remove(proxy_key).is_some() {
                if map.is_empty() {
                    let _ = fs::remove_file(&fallback);
                } else if let Ok(json) = serde_json::to_string_pretty(&map) {
                    let _ = write_restricted_file(&fallback, &json);
                }
            }
        }
    }
}

pub fn delete_config(path: &Path) -> Result<()> {
    let settings = load_settings(path);
    if let Some(px) = settings.proxy_url.as_deref() {
        if let Some(key) = proxy_password_key(px) {
            delete_proxy_password(&key, path);
        }
        if let Ok(entry) = keyring_entry(&format!("proxy-pass:{}", strip_proxy_password(px))) {
            let _ = entry.delete_credential();
        }
        if let Ok(entry) = keyring_entry(&format!("proxy-pass:{}", px)) {
            let _ = entry.delete_credential();
        }
    }
    let proxy_fallback = path.with_file_name("proxy-auth.json");
    if let Ok(raw) = fs::read_to_string(&proxy_fallback) {
        if let Ok(map) = serde_json::from_str::<std::collections::BTreeMap<String, String>>(&raw) {
            for k in map.keys() {
                if let Ok(entry) = keyring_entry(&format!("proxy-pass:{k}")) {
                    let _ = entry.delete_credential();
                }
            }
        }
    }
    if proxy_fallback.exists() {
        let _ = fs::remove_file(&proxy_fallback);
    }
    let settings_file = settings_path_for(path);
    if settings_file.exists() {
        let _ = fs::remove_file(&settings_file);
    }
    if let Ok(raw) = fs::read_to_string(path) {
        if let Ok(p) = serde_json::from_str::<PersistedConfig>(&raw) {
            if let Ok(entry) = keyring_entry(&format!("node-secret:{}", p.node_id)) {
                let _ = entry.delete_credential();
            }
        }
    }
    if path.exists() {
        fs::remove_file(path)?;
    }
    Ok(())
}

pub fn store_proxy_password(proxy_key: &str, password: &str, cfg_path: &Path) -> Result<()> {
    if !should_force_file_fallback() {
        if let Ok(entry) = keyring_entry(&format!("proxy-pass:{proxy_key}")) {
            if entry.set_password(password).is_ok() {
                return Ok(());
            }
        }
    }
    let fallback = cfg_path.with_file_name("proxy-auth.json");
    let mut map: std::collections::BTreeMap<String, String> = fs::read_to_string(&fallback)
        .ok()
        .and_then(|s| serde_json::from_str(&s).ok())
        .unwrap_or_default();
    map.insert(proxy_key.to_string(), password.to_string());
    write_restricted_file(&fallback, &serde_json::to_string_pretty(&map)?)?;
    Ok(())
}

pub fn load_proxy_password(proxy_key: &str, cfg_path: &Path) -> Option<String> {
    if !should_force_file_fallback() {
        if let Ok(entry) = keyring_entry(&format!("proxy-pass:{proxy_key}")) {
            if let Ok(pw) = entry.get_password() {
                return Some(pw);
            }
        }
    }
    let fallback = cfg_path.with_file_name("proxy-auth.json");
    let raw = fs::read_to_string(&fallback).ok()?;
    let map: std::collections::BTreeMap<String, String> = serde_json::from_str(&raw).ok()?;
    map.get(proxy_key).cloned()
}

pub fn redact_proxy_url(raw: &str) -> String {
    match Url::parse(raw) {
        Ok(mut u) => {
            if !u.username().is_empty() || u.password().is_some() {
                let _ = u.set_username("REDACTED");
                let _ = u.set_password(Some("REDACTED"));
            }
            u.to_string()
        }
        Err(_) => "<invalid-proxy-url>".to_string(),
    }
}

pub fn strip_proxy_password(raw: &str) -> String {
    match Url::parse(raw) {
        Ok(mut u) => {
            let _ = u.set_password(None);
            u.to_string()
        }
        Err(_) => "<invalid-proxy-url>".to_string(),
    }
}

pub fn generate_or_load_salt(path: &Path) -> String {
    if let Ok(raw) = fs::read_to_string(path) {
        if let Ok(c) = serde_json::from_str::<PersistedConfig>(&raw) {
            if !c.install_salt.is_empty() {
                return c.install_salt;
            }
        }
    }
    let mut buf = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut buf);
    hex::encode(buf)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_debug_redacts_secret_and_proxy_url() {
        let cfg = NodeConfig {
            server_origin: "https://cordova.example".into(),
            node_id: "node-1".into(),
            node_secret: "super-secret-value".into(),
            install_salt: "salt-1".into(),
        };
        let dbg = format!("{cfg:?}");
        assert!(!dbg.contains("super-secret-value"));
        assert!(dbg.contains("[REDACTED]"));
        let settings_dbg = format!(
            "{:?}",
            NodeSettings {
                proxy_url: Some("socks5h://alice:s3cr3t@127.0.0.1:9050".into()),
                ..Default::default()
            }
        );
        assert!(!settings_dbg.contains("s3cr3t"));
        assert!(settings_dbg.contains("REDACTED"));
        let red = redact_proxy_url("socks5h://alice:s3cr3t@127.0.0.1:9050");
        assert!(!red.contains("alice") && !red.contains("s3cr3t"));
        assert!(red.contains("127.0.0.1:9050"));

        let win_model = resolve_model_dir_with_env("windows", |k| match k {
            "LOCALAPPDATA" => Some("C:\\Users\\alice\\AppData\\Local".into()),
            _ => None,
        });
        assert!(win_model.to_string_lossy().contains("cordova-node"));
    }

    #[test]
    fn test_windows_macos_linux_config_paths() {
        let win = resolve_config_path_with_env("windows", |k| match k {
            "APPDATA" => Some("C:\\Users\\alice\\AppData\\Roaming".into()),
            _ => None,
        });
        assert!(win.to_string_lossy().contains("AppData"));

        let win_prof = resolve_config_path_with_env("windows", |k| match k {
            "USERPROFILE" => Some("C:\\Users\\bob".into()),
            _ => None,
        });
        assert!(win_prof.to_string_lossy().contains("bob"));

        let mac = resolve_config_path_with_env("macos", |k| match k {
            "HOME" => Some("/Users/carol".into()),
            _ => None,
        });
        assert_eq!(
            mac,
            PathBuf::from("/Users/carol/Library/Application Support/cordova/config.json")
        );

        let lin = resolve_config_path_with_env("linux", |k| match k {
            "XDG_CONFIG_HOME" => Some("/tmp/xdg".into()),
            _ => None,
        });
        assert_eq!(lin, PathBuf::from("/tmp/xdg/cordova-node/config.json"));
    }

    #[test]
    fn test_file_fallback_permissions_and_settings_roundtrip() {
        let dir = std::env::temp_dir().join(format!("cordova-cred-test-{}", rand::random::<u64>()));
        let path = dir.join("config.json");
        let cfg = NodeConfig {
            server_origin: "https://localhost:8443".into(),
            node_id: "node-fb".into(),
            node_secret: "secret-abc".into(),
            install_salt: "salt-xyz".into(),
        };
        let used_keyring = save_config_with_keyring(&path, &cfg, false).unwrap();
        assert!(!used_keyring);
        let loaded = load_config(&path).unwrap();
        assert_eq!(loaded.node_secret, "secret-abc");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&path).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600);
        }
        let mut s = load_settings(&path);
        s.max_disk_gib = 40;
        s.max_concurrency = 2;
        save_settings(&path, &s).unwrap();
        assert_eq!(load_settings(&path).max_disk_gib, 40);
        assert_eq!(load_settings(&path).max_concurrency, 2);
        let stripped = strip_proxy_password("socks5h://alice:s3cr3t@127.0.0.1:9050");
        assert!(
            stripped.contains("alice")
                && !stripped.contains("s3cr3t")
                && !stripped.contains("REDACTED")
        );
        let _ = fs::remove_dir_all(dir);
    }

    #[test]
    fn test_delete_config_removes_settings_and_proxy_key() {
        let dir = std::env::temp_dir().join(format!("cordova-cred-del-{}", rand::random::<u64>()));
        let path = dir.join("config.json");
        let cfg = NodeConfig {
            server_origin: "https://localhost:8443".into(),
            node_id: "node-del".into(),
            node_secret: "secret-del".into(),
            install_salt: "salt-del".into(),
        };
        save_config_with_keyring(&path, &cfg, false).unwrap();
        let px_url = "socks5h://alice:pw@127.0.0.1:9050";
        let key = proxy_password_key(px_url).expect("proxy key");
        assert_eq!(key, "127.0.0.1:9050");

        let mut s = load_settings(&path);
        s.proxy_url = Some(strip_proxy_password(px_url));
        save_settings(&path, &s).unwrap();
        let fallback = path.with_file_name("proxy-auth.json");
        let mut map = std::collections::BTreeMap::new();
        map.insert(key.clone(), "pw".to_string());
        write_restricted_file(&fallback, &serde_json::to_string_pretty(&map).unwrap()).unwrap();

        delete_config(&path).unwrap();
        assert!(!path.exists());
        assert!(!settings_path_for(&path).exists());
        assert!(!fallback.exists());
        let _ = fs::remove_dir_all(dir);
    }
}
