#![forbid(unsafe_code)]

use anyhow::{bail, Context, Result};
use reqwest::Client;
use rustls_pki_types::pem::PemObject;
use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio_rustls::TlsConnector;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::protocol::WebSocketConfig;
use tokio_tungstenite::WebSocketStream;
use url::Url;

pub trait AsyncStream: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin + Send {}
impl<T: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin + Send> AsyncStream for T {}

pub type BoxedStream = Box<dyn AsyncStream>;
pub type WsSocket = WebSocketStream<BoxedStream>;

#[derive(Clone)]
pub struct ProxyConfig {
    pub host: String,
    pub port: u16,
    pub username: Option<String>,
    pub password: Option<String>,
    pub raw_redacted: String,
}

impl fmt::Debug for ProxyConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ProxyConfig")
            .field("url", &self.raw_redacted)
            .finish()
    }
}

impl fmt::Display for ProxyConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.raw_redacted)
    }
}

const SOCKS5_IO_TIMEOUT: Duration = Duration::from_secs(15);
const HTTP_CONNECT_TIMEOUT: Duration = Duration::from_secs(15);
const HTTP_READ_TIMEOUT: Duration = Duration::from_secs(60);
const WS_CONNECT_TIMEOUT: Duration = Duration::from_secs(15);

fn percent_decode_component(raw: &str) -> Result<String> {
    let bytes = raw.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            if i + 2 >= bytes.len() {
                bail!("invalid percent-encoding in proxy credential");
            }
            let h1 = char::from(bytes[i + 1]).to_digit(16);
            let h2 = char::from(bytes[i + 2]).to_digit(16);
            match (h1, h2) {
                (Some(a), Some(b)) => {
                    out.push(((a << 4) | b) as u8);
                    i += 3;
                    continue;
                }
                _ => bail!("invalid hex escape in proxy credential"),
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8(out).context("proxy credential is not valid UTF-8")
}

pub fn parse_socks5h_url(raw: &str) -> Result<ProxyConfig> {
    let trimmed = raw.trim();
    let parsed = Url::parse(trimmed).context("invalid proxy URL")?;
    if parsed.scheme() != "socks5h" {
        bail!(
            "proxy must use socks5h:// scheme for mandatory remote DNS (got {})",
            parsed.scheme()
        );
    }
    let host = parsed
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("proxy URL missing host"))?
        .to_string();
    let port = parsed
        .port()
        .ok_or_else(|| anyhow::anyhow!("proxy URL missing explicit port"))?;

    let username = if parsed.username().is_empty() {
        None
    } else {
        Some(percent_decode_component(parsed.username())?)
    };
    let password = match parsed.password() {
        Some(p) => Some(percent_decode_component(p)?),
        None => None,
    };

    let mut red = parsed.clone();
    if username.is_some() || password.is_some() {
        let _ = red.set_username("REDACTED");
        let _ = red.set_password(Some("REDACTED"));
    }

    Ok(ProxyConfig {
        host,
        port,
        username,
        password,
        raw_redacted: red.to_string(),
    })
}

pub fn effective_ca_cert_path(explicit: Option<&Path>) -> Option<PathBuf> {
    if let Some(p) = explicit {
        return Some(p.to_path_buf());
    }
    for key in ["CORDOVA_CA_CERT", "SSL_CERT_FILE"] {
        if let Some(val) = std::env::var_os(key) {
            if !val.is_empty() {
                return Some(PathBuf::from(val));
            }
        }
    }
    None
}

pub fn build_http_client(ca_cert: Option<&Path>, proxy_url: Option<&str>) -> Result<Client> {
    build_http_client_pinned(ca_cert, proxy_url, None)
}

pub fn build_http_client_pinned(
    ca_cert: Option<&Path>,
    proxy_url: Option<&str>,
    pinned_resolve: Option<(&str, &[std::net::SocketAddr])>,
) -> Result<Client> {
    let mut builder = Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .connect_timeout(HTTP_CONNECT_TIMEOUT)
        .read_timeout(HTTP_READ_TIMEOUT);
    if let Some((host, addrs)) = pinned_resolve {
        builder = builder.resolve_to_addrs(host, addrs);
    }
    if let Some(px) = proxy_url {
        let cfg = parse_socks5h_url(px)?;
        let mut p = reqwest::Proxy::all(px)
            .with_context(|| format!("invalid proxy {}", cfg.raw_redacted))?;
        if let Some(u) = cfg.username.as_deref() {
            p = p.basic_auth(u, cfg.password.as_deref().unwrap_or(""));
        }
        builder = builder.proxy(p);
    } else {
        builder = builder.no_proxy();
    }
    if let Some(path) = effective_ca_cert_path(ca_cert) {
        let pem = std::fs::read(&path)
            .with_context(|| format!("reading CA bundle {}", path.display()))?;
        let certs = reqwest::Certificate::from_pem_bundle(&pem)?;
        for cert in certs {
            builder = builder.add_root_certificate(cert);
        }
    }
    Ok(builder.build()?)
}

#[allow(deprecated)]
fn ring_crypto_provider() -> Arc<rustls::crypto::CryptoProvider> {
    Arc::new(rustls::crypto::ring::default_provider())
}

pub fn build_rustls_config(ca_cert: Option<&Path>) -> Result<Arc<rustls::ClientConfig>> {
    let provider = ring_crypto_provider();
    let _ = rustls::crypto::CryptoProvider::install_default((*provider).clone());
    let mut roots =
        rustls::RootCertStore::from_iter(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
    if let Some(path) = effective_ca_cert_path(ca_cert) {
        let pem = std::fs::read(&path)
            .with_context(|| format!("reading CA bundle {}", path.display()))?;
        let mut count = 0usize;
        for cert in rustls_pki_types::CertificateDer::pem_slice_iter(&pem) {
            roots.add(cert?)?;
            count += 1;
        }
        if count == 0 {
            bail!("no PEM certificates found in {}", path.display());
        }
    }
    let cfg = rustls::ClientConfig::builder_with_provider(provider)
        .with_safe_default_protocol_versions()?
        .with_root_certificates(roots)
        .with_no_client_auth();
    Ok(Arc::new(cfg))
}

/// Fail-closed RFC 1928 SOCKS5h connector sending ATYP=0x03 remote domain name.
/// Never falls back to direct connection and never resolves `target_host` locally.
pub async fn socks5h_connect(
    proxy: &ProxyConfig,
    target_host: &str,
    target_port: u16,
) -> Result<TcpStream> {
    let host_bytes = target_host.as_bytes();
    if host_bytes.is_empty() || host_bytes.len() > 255 {
        bail!("target hostname length invalid for SOCKS5h ATYP=0x03");
    }

    let mut stream = tokio::time::timeout(
        SOCKS5_IO_TIMEOUT,
        TcpStream::connect((proxy.host.as_str(), proxy.port)),
    )
    .await
    .map_err(|_| anyhow::anyhow!("fail-closed: SOCKS5h TCP connect timed out for {}", proxy))?
    .with_context(|| format!("fail-closed: unable to reach SOCKS5h proxy {}", proxy))?;

    // 1. Greeting
    let has_auth = proxy.username.is_some() || proxy.password.is_some();
    if has_auth {
        tokio::time::timeout(
            SOCKS5_IO_TIMEOUT,
            stream.write_all(&[0x05, 0x02, 0x00, 0x02]),
        )
        .await
        .map_err(|_| anyhow::anyhow!("SOCKS5h greeting write timed out"))??;
    } else {
        tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.write_all(&[0x05, 0x01, 0x00]))
            .await
            .map_err(|_| anyhow::anyhow!("SOCKS5h greeting write timed out"))??;
    }
    let mut method_rep = [0u8; 2];
    tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut method_rep))
        .await
        .map_err(|_| anyhow::anyhow!("SOCKS5h greeting read timed out"))??;
    if method_rep[0] != 0x05 {
        bail!(
            "invalid SOCKS version {} from proxy {}",
            method_rep[0],
            proxy
        );
    }

    match method_rep[1] {
        0x00 => {}
        0x02 => {
            if !has_auth {
                bail!(
                    "SOCKS5h proxy {} selected unoffered auth method 0x02",
                    proxy
                );
            }
            let user = proxy.username.as_deref().unwrap_or("");
            let pass = proxy.password.as_deref().unwrap_or("");
            if user.len() > 255 || pass.len() > 255 {
                bail!("SOCKS5 username/password too long");
            }
            let mut auth_req = Vec::with_capacity(3 + user.len() + pass.len());
            auth_req.push(0x01);
            auth_req.push(user.len() as u8);
            auth_req.extend_from_slice(user.as_bytes());
            auth_req.push(pass.len() as u8);
            auth_req.extend_from_slice(pass.as_bytes());
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.write_all(&auth_req))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h auth write timed out"))??;
            let mut auth_rep = [0u8; 2];
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut auth_rep))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h auth read timed out"))??;
            if auth_rep[0] != 0x01 || auth_rep[1] != 0x00 {
                bail!("SOCKS5h proxy {} rejected credentials", proxy);
            }
        }
        other => bail!(
            "SOCKS5h proxy {} rejected auth methods (0x{:02x})",
            proxy,
            other
        ),
    }

    // 2. CONNECT ATYP=0x03 (remote DNS)
    let mut conn_req = Vec::with_capacity(7 + host_bytes.len());
    conn_req.extend_from_slice(&[0x05, 0x01, 0x00, 0x03, host_bytes.len() as u8]);
    conn_req.extend_from_slice(host_bytes);
    conn_req.extend_from_slice(&target_port.to_be_bytes());
    tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.write_all(&conn_req))
        .await
        .map_err(|_| anyhow::anyhow!("SOCKS5h connect write timed out"))??;

    let mut hdr = [0u8; 4];
    tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut hdr))
        .await
        .map_err(|_| anyhow::anyhow!("SOCKS5h connect read timed out"))??;
    if hdr[0] != 0x05 || hdr[1] != 0x00 {
        bail!(
            "SOCKS5h proxy {} failed to tunnel connect (reply=0x{:02x})",
            proxy,
            hdr[1]
        );
    }
    match hdr[3] {
        0x01 => {
            let mut skip = [0u8; 6];
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut skip))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h bind read timed out"))??;
        }
        0x03 => {
            let mut len = [0u8; 1];
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut len))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h bind read timed out"))??;
            let mut skip = vec![0u8; len[0] as usize + 2];
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut skip))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h bind read timed out"))??;
        }
        0x04 => {
            let mut skip = [0u8; 18];
            tokio::time::timeout(SOCKS5_IO_TIMEOUT, stream.read_exact(&mut skip))
                .await
                .map_err(|_| anyhow::anyhow!("SOCKS5h bind read timed out"))??;
        }
        other => bail!(
            "SOCKS5h proxy {} returned invalid ATYP 0x{:02x}",
            proxy,
            other
        ),
    }

    Ok(stream)
}

pub async fn connect_ws_stream(
    ws_url: &str,
    auth_bearer: &str,
    ca_cert: Option<&Path>,
    proxy_url: Option<&str>,
) -> Result<WsSocket> {
    connect_ws_stream_with_options(ws_url, auth_bearer, ca_cert, proxy_url, false).await
}

pub async fn connect_ws_stream_with_options(
    ws_url: &str,
    auth_bearer: &str,
    ca_cert: Option<&Path>,
    proxy_url: Option<&str>,
    allow_insecure_transport: bool,
) -> Result<WsSocket> {
    let parsed = Url::parse(ws_url).context("invalid websocket URL")?;
    let raw_host = parsed
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("websocket URL missing host"))?;
    let host = raw_host
        .strip_prefix('[')
        .and_then(|s| s.strip_suffix(']'))
        .unwrap_or(raw_host)
        .to_string();
    let is_tls = match parsed.scheme() {
        "wss" => true,
        "ws" => {
            if !allow_insecure_transport {
                bail!(
                    "plaintext ws:// transport refused unless --dev-insecure-transport is enabled"
                );
            }
            false
        }
        other => bail!("unsupported websocket scheme: {}", other),
    };
    let port = parsed
        .port_or_known_default()
        .ok_or_else(|| anyhow::anyhow!("websocket URL missing port"))?;

    let tcp = if let Some(px_raw) = proxy_url {
        let px = parse_socks5h_url(px_raw)?;
        socks5h_connect(&px, &host, port).await?
    } else {
        tokio::time::timeout(
            WS_CONNECT_TIMEOUT,
            TcpStream::connect((host.as_str(), port)),
        )
        .await
        .map_err(|_| anyhow::anyhow!("connect TCP {}:{} timed out", host, port))?
        .with_context(|| format!("connect TCP {}:{}", host, port))?
    };

    let boxed: BoxedStream = if is_tls {
        let tls_cfg = build_rustls_config(ca_cert)?;
        let connector = TlsConnector::from(tls_cfg);
        let server_name = rustls_pki_types::ServerName::try_from(host.clone())
            .map_err(|_| anyhow::anyhow!("invalid TLS hostname {}", host))?;
        let tls_stream =
            tokio::time::timeout(WS_CONNECT_TIMEOUT, connector.connect(server_name, tcp))
                .await
                .map_err(|_| anyhow::anyhow!("TLS handshake timed out for {}", host))??;
        Box::new(tls_stream)
    } else {
        Box::new(tcp)
    };

    let mut req = ws_url.into_client_request()?;
    req.headers_mut()
        .insert("Authorization", format!("Bearer {}", auth_bearer).parse()?);

    let ws_cfg = WebSocketConfig {
        max_message_size: Some(1_048_576),
        max_frame_size: Some(1_048_576),
        ..Default::default()
    };
    let (ws_stream, _) = tokio::time::timeout(
        WS_CONNECT_TIMEOUT,
        tokio_tungstenite::client_async_with_config(req, boxed, Some(ws_cfg)),
    )
    .await
    .map_err(|_| anyhow::anyhow!("websocket handshake timed out for {}", host))??;
    Ok(ws_stream)
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::net::TcpListener;

    #[test]
    fn test_rejects_non_socks5h_and_redacts_creds() {
        assert!(parse_socks5h_url("socks5://127.0.0.1:9050").is_err());
        assert!(parse_socks5h_url("http://127.0.0.1:8080").is_err());
        let px = parse_socks5h_url("socks5h://bob:secretpass@127.0.0.1:9050").unwrap();
        let dbg = format!("{px:?}");
        assert!(!dbg.contains("secretpass") && !dbg.contains("bob"));
        assert!(dbg.contains("REDACTED"));
    }

    #[tokio::test]
    async fn test_socks5h_remote_dns_and_fail_closed() {
        // 1. Fail-closed: unreachable proxy must fail immediately and never connect to local target!
        let target_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let target_port = target_listener.local_addr().unwrap().port();
        let accepted = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let acc_clone = accepted.clone();
        let target_task = tokio::spawn(async move {
            if let Ok((_s, _)) = target_listener.accept().await {
                acc_clone.store(true, std::sync::atomic::Ordering::SeqCst);
            }
        });

        let dead_port = {
            let tmp = TcpListener::bind("127.0.0.1:0").await.unwrap();
            tmp.local_addr().unwrap().port()
        };
        let px = parse_socks5h_url(&format!("socks5h://127.0.0.1:{dead_port}")).unwrap();
        assert!(socks5h_connect(&px, "127.0.0.1", target_port)
            .await
            .is_err());
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
        assert!(!accepted.load(std::sync::atomic::Ordering::SeqCst));
        target_task.abort();

        // 2. Mock SOCKS5h server asserts ATYP=0x03 remote domain name with user/pass auth
        let px_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let px_addr = px_listener.local_addr().unwrap();
        let observed_host = std::sync::Arc::new(tokio::sync::Mutex::new(String::new()));
        let obs_clone = observed_host.clone();

        let srv = tokio::spawn(async move {
            let (mut s, _) = px_listener.accept().await.unwrap();
            let mut g = [0u8; 4];
            s.read_exact(&mut g).await.unwrap();
            assert_eq!(g[0], 0x05);
            // Select username/password auth (0x02)
            s.write_all(&[0x05, 0x02]).await.unwrap();

            let mut ah = [0u8; 2];
            s.read_exact(&mut ah).await.unwrap();
            let mut u = vec![0u8; ah[1] as usize];
            s.read_exact(&mut u).await.unwrap();
            let mut plen = [0u8; 1];
            s.read_exact(&mut plen).await.unwrap();
            let mut p = vec![0u8; plen[0] as usize];
            s.read_exact(&mut p).await.unwrap();
            assert_eq!(u, b"toruser");
            assert_eq!(p, b"torpass");
            s.write_all(&[0x01, 0x00]).await.unwrap();

            let mut req_hdr = [0u8; 5];
            s.read_exact(&mut req_hdr).await.unwrap();
            assert_eq!(req_hdr[0..4], [0x05, 0x01, 0x00, 0x03]);
            let mut host = vec![0u8; req_hdr[4] as usize];
            s.read_exact(&mut host).await.unwrap();
            let mut port_b = [0u8; 2];
            s.read_exact(&mut port_b).await.unwrap();
            *obs_clone.lock().await = String::from_utf8(host).unwrap();
            s.write_all(&[0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 80])
                .await
                .unwrap();
        });

        let px = parse_socks5h_url(&format!("socks5h://toruser:torpass@{}", px_addr)).unwrap();
        let _conn = socks5h_connect(&px, "nonexistent.cordova.onion", 443)
            .await
            .unwrap();
        srv.await.unwrap();
        assert_eq!(*observed_host.lock().await, "nonexistent.cordova.onion");
    }

    #[tokio::test]
    async fn test_percent_decoded_socks5h_and_ws_rejects_cleartext_by_default() {
        let px = parse_socks5h_url("socks5h://user%40ex:p%3Ass%251@127.0.0.1:9050").unwrap();
        assert_eq!(px.username.as_deref(), Some("user@ex"));
        assert_eq!(px.password.as_deref(), Some("p:ss%1"));

        let err = connect_ws_stream("ws://127.0.0.1:9999/api/node/ws", "tok", None, None)
            .await
            .err()
            .unwrap();
        assert!(err.to_string().contains("ws://"));
    }

    #[tokio::test]
    async fn test_socks5h_rejects_unoffered_auth_and_bad_auth_version() {
        // Case 1: no credentials offered, server selects 0x02 anyway -> reject
        let l1 = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr1 = l1.local_addr().unwrap();
        let s1 = tokio::spawn(async move {
            let (mut s, _) = l1.accept().await.unwrap();
            let mut g = [0u8; 3];
            s.read_exact(&mut g).await.unwrap();
            assert_eq!(g, [0x05, 0x01, 0x00]);
            s.write_all(&[0x05, 0x02]).await.unwrap();
        });
        let px1 = parse_socks5h_url(&format!("socks5h://{}", addr1)).unwrap();
        let err1 = socks5h_connect(&px1, "example.onion", 443)
            .await
            .unwrap_err();
        assert!(err1.to_string().contains("unoffered auth method"));
        s1.await.unwrap();

        // Case 2: RFC 1929 auth reply with bad version byte (0x05 instead of 0x01) -> reject
        let l2 = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr2 = l2.local_addr().unwrap();
        let s2 = tokio::spawn(async move {
            let (mut s, _) = l2.accept().await.unwrap();
            let mut g = [0u8; 4];
            s.read_exact(&mut g).await.unwrap();
            s.write_all(&[0x05, 0x02]).await.unwrap();
            let mut ah = [0u8; 2];
            s.read_exact(&mut ah).await.unwrap();
            let mut u = vec![0u8; ah[1] as usize];
            s.read_exact(&mut u).await.unwrap();
            let mut plen = [0u8; 1];
            s.read_exact(&mut plen).await.unwrap();
            let mut p = vec![0u8; plen[0] as usize];
            s.read_exact(&mut p).await.unwrap();
            s.write_all(&[0x05, 0x00]).await.unwrap();
        });
        let px2 = parse_socks5h_url(&format!("socks5h://u:p@{}", addr2)).unwrap();
        let err2 = socks5h_connect(&px2, "example.onion", 443)
            .await
            .unwrap_err();
        assert!(err2.to_string().contains("rejected credentials"));
        s2.await.unwrap();
    }
}
