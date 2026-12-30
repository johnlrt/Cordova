#!/usr/bin/env python3
"""Zero-dependency Python 3 fallback static server + unbuffered SSE proxy for Cordova Client App (PC #3)."""

import argparse
import hmac
import http.client
import json
import os
import secrets
import select
import ssl
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlparse

APP_DIR = Path(__file__).resolve().parent
HOST = "127.0.0.1"
PORT = int(os.environ.get("CORDOVA_CLIENT_PORT", "4173") or "4173")
DEFAULT_SERVER = os.environ.get("CORDOVA_DEFAULT_SERVER", "").strip().rstrip("/")
DEV_INSECURE_TLS = False
MAX_BODY_BYTES = 1024 * 1024
SECURITY_HEADERS = (
    ("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' https: http://127.0.0.1:* http://localhost:*; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"),
    ("X-Content-Type-Options", "nosniff"),
    ("X-Frame-Options", "DENY"),
    ("Referrer-Policy", "no-referrer"),
)
SESSION_TOKEN = secrets.token_hex(32)
ALLOWED_HOSTS = {f"127.0.0.1:{PORT}", f"localhost:{PORT}"}
ALLOWED_ORIGINS = {f"http://127.0.0.1:{PORT}", f"http://localhost:{PORT}"}

CA_CERT_PATH = os.environ.get("CORDOVA_CA_CERT", "").strip()
if not CA_CERT_PATH or not os.path.isfile(CA_CERT_PATH):
    local_ca = APP_DIR / "ca.crt"
    CA_CERT_PATH = str(local_ca) if local_ca.is_file() else ""

STATIC_FILES = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/index.html": ("index.html", "text/html; charset=utf-8"),
    "/app.js": ("app.js", "application/javascript; charset=utf-8"),
    "/styles.css": ("styles.css", "text/css; charset=utf-8"),
}

ALLOWED_PROXY_ENDPOINTS = {
    ("GET", "/healthz"),
    ("GET", "/v1/models"),
    ("POST", "/v1/chat/completions"),
}


def _validate_target_base(raw_target: str):
    if not raw_target or "?" in raw_target or "#" in raw_target:
        return None
    parsed = urlparse(raw_target)
    if parsed.scheme not in ("http", "https"):
        return None
    if parsed.username is not None or parsed.password is not None or "@" in parsed.netloc:
        return None
    if parsed.params or parsed.query or parsed.fragment:
        return None
    if parsed.path not in ("", "/"):
        return None
    try:
        port = parsed.port
    except ValueError:
        return None
    if not parsed.hostname:
        return None
    return parsed, port


class CordovaClientHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stdout.write("[PROXY] " + (fmt % args) + "\n")
        sys.stdout.flush()

    def _send_security_headers(self):
        for k, v in SECURITY_HEADERS:
            self.send_header(k, v)

    def send_json(self, status_code: int, obj: dict):
        data = json.dumps(obj).encode("utf-8")
        self.send_response(status_code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Cache-Control", "no-store")
        self._send_security_headers()
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def _check_local_request(self, require_token: bool = False) -> bool:
        host = (self.headers.get("Host") or "").strip().lower()
        if host not in ALLOWED_HOSTS:
            self.send_json(403, {"error": {"code": "forbidden", "message": "Invalid Host header"}})
            return False
        sfs = (self.headers.get("Sec-Fetch-Site") or "").strip().lower()
        if sfs == "cross-site":
            self.send_json(403, {"error": {"code": "forbidden", "message": "Cross-site requests are forbidden"}})
            return False
        origin = (self.headers.get("Origin") or "").strip().lower()
        if origin and origin not in ALLOWED_ORIGINS:
            self.send_json(403, {"error": {"code": "forbidden", "message": "Invalid Origin header"}})
            return False
        if require_token:
            token = (self.headers.get("X-Cordova-Proxy-Token") or "").strip()
            if not token or not hmac.compare_digest(token.encode("utf-8"), SESSION_TOKEN.encode("utf-8")):
                self.send_json(403, {"error": {"code": "forbidden", "message": "Missing or invalid X-Cordova-Proxy-Token"}})
                return False
        return True

    def do_HEAD(self):
        path = urlparse(self.path).path
        if path.startswith("/proxy/"):
            if not self._check_local_request(require_token=True):
                return
            return self.send_json(405, {"error": {"code": "method_not_allowed", "message": "HEAD not allowed on proxy endpoints"}})
        if not self._check_local_request(require_token=False):
            return
        return self._serve_static(path, head_only=True)

    def do_GET(self):
        path = urlparse(self.path).path
        if path == "/proxy/info":
            if not self._check_local_request(require_token=True):
                return
            return self.send_json(
                200,
                {
                    "proxyMode": True,
                    "runtime": "python3",
                    "hasCaCert": bool(CA_CERT_PATH),
                    "caCertPath": CA_CERT_PATH or None,
                    "allowInsecureLanTls": bool(DEV_INSECURE_TLS and not CA_CERT_PATH),
                    "defaultServerUrl": DEFAULT_SERVER,
                },
            )
        if path.startswith("/proxy/"):
            return self._handle_proxy("GET", path[len("/proxy") :])
        if not self._check_local_request(require_token=False):
            return
        return self._serve_static(path)

    def do_POST(self):
        path = urlparse(self.path).path
        if path.startswith("/proxy/"):
            return self._handle_proxy("POST", path[len("/proxy") :])
        if not self._check_local_request(require_token=False):
            return
        self.send_error(405, "Method Not Allowed")

    def _serve_static(self, path: str, head_only: bool = False):
        entry = STATIC_FILES.get(path)
        if not entry:
            self.send_error(404, "Not Found")
            return
        fname, mime = entry
        full = APP_DIR / fname
        if not full.is_file():
            self.send_error(404, "Not Found")
            return
        data = full.read_bytes()
        if fname == "index.html":
            text = data.decode("utf-8")
            meta_tag = f'  <meta name="cordova-proxy-token" content="{SESSION_TOKEN}">\n</head>'
            if "</head>" in text:
                text = text.replace("</head>", meta_tag, 1)
            data = text.encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", mime)
        self.send_header("Cache-Control", "no-store")
        self._send_security_headers()
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if not head_only:
            self.wfile.write(data)

    def _handle_proxy(self, method: str, upstream_path: str):
        if not self._check_local_request(require_token=True):
            return
        if (method, upstream_path) not in ALLOWED_PROXY_ENDPOINTS:
            return self.send_json(
                403,
                {"error": {"code": "forbidden", "message": f"{method} {upstream_path} not allowed"}},
            )

        target_base = (self.headers.get("X-Cordova-Target") or DEFAULT_SERVER or "").strip()
        if not target_base:
            return self.send_json(
                400,
                {"error": {"code": "invalid_request", "message": "Не указан URL сервера Cordova"}},
            )

        validated = _validate_target_base(target_base)
        if validated is None:
            return self.send_json(
                400,
                {"error": {"code": "invalid_request", "message": f"Некорректный URL (допускается только scheme://host[:port]): {target_base}"}},
            )
        parsed, target_port = validated

        if parsed.scheme == "http" and self.headers.get("Authorization") and not DEV_INSECURE_TLS:
            return self.send_json(
                403,
                {
                    "error": {
                        "code": "insecure_transport_blocked",
                        "message": "Отправка Authorization по незашифрованному http:// заблокирована. Используйте https:// или запустите прокси с флагом --dev-insecure-tls.",
                    }
                },
            )

        if (self.headers.get("Transfer-Encoding") or "").strip():
            return self.send_json(411, {"error": {"code": "length_required", "message": "Transfer-Encoding request body not supported"}})
        raw_cl = (self.headers.get("Content-Length") or "0").strip()
        try:
            content_len = int(raw_cl) if raw_cl else 0
            if content_len < 0:
                raise ValueError("negative content length")
        except (ValueError, TypeError):
            return self.send_json(400, {"error": {"code": "invalid_request", "message": "Invalid Content-Length"}})
        if content_len > MAX_BODY_BYTES:
            return self.send_json(413, {"error": {"code": "payload_too_large", "message": "Request body exceeds 1 MiB limit"}})
        body = self.rfile.read(content_len) if content_len > 0 else None

        headers = {"Host": parsed.netloc, "Accept": self.headers.get("Accept", "*/*")}
        for hdr in ("Authorization", "Content-Type", "Idempotency-Key"):
            val = self.headers.get(hdr)
            if val:
                headers[hdr] = val

        # Never honor X-Cordova-Insecure-Tls from HTTP headers; only explicit CLI flag when no ca.crt is loaded.
        allow_insecure_tls = bool(DEV_INSECURE_TLS and not CA_CERT_PATH)
        started = time.time()
        conn = None
        headers_sent = False
        try:
            if parsed.scheme == "https":
                if CA_CERT_PATH:
                    ctx = ssl.create_default_context(cafile=CA_CERT_PATH)
                elif allow_insecure_tls:
                    ctx = ssl._create_unverified_context()
                else:
                    ctx = ssl.create_default_context()
                conn = http.client.HTTPSConnection(
                    parsed.hostname, target_port or 443, timeout=160, context=ctx
                )
            else:
                conn = http.client.HTTPConnection(parsed.hostname, target_port or 80, timeout=160)

            conn.request(method, upstream_path, body=body, headers=headers)
            resp = conn.getresponse()

            headers_sent = True
            self.send_response(resp.status)
            ctype = resp.getheader("Content-Type")
            if ctype:
                self.send_header("Content-Type", ctype)
            req_id = resp.getheader("X-Request-ID")
            if req_id:
                self.send_header("X-Request-ID", req_id)
            retry_after = resp.getheader("Retry-After")
            if retry_after:
                self.send_header("Retry-After", retry_after)
            self.send_header("Cache-Control", "no-store")
            self._send_security_headers()

            bodiless = (100 <= resp.status < 200) or resp.status in (204, 304) or method == "HEAD"
            if bodiless:
                self.end_headers()
            else:
                self.send_header("Transfer-Encoding", "chunked")
                self.end_headers()
                client_sock = self.connection
                while True:
                    # Monitor client socket for disconnect/EOF so upstream KV slot is freed immediately.
                    try:
                        readable, _, _ = select.select([client_sock], [], [], 0)
                        if readable:
                            peek = client_sock.recv(1, getattr(__import__("socket"), "MSG_PEEK", 0))
                            if not peek:
                                break
                    except OSError:
                        break
                    chunk = resp.read1(1024) if hasattr(resp, "read1") else resp.read(1024)
                    if not chunk:
                        break
                    self.wfile.write(f"{len(chunk):x}\r\n".encode("ascii") + chunk + b"\r\n")
                    self.wfile.flush()
                self.wfile.write(b"0\r\n\r\n")
                self.wfile.flush()
            elapsed = int((time.time() - started) * 1000)
            self.log_message("%s %s%s -> %s (%d ms)", method, target_base, upstream_path, resp.status, elapsed)
        except ssl.SSLError as exc:
            if not headers_sent:
                self.send_json(
                    502,
                    {
                        "error": {
                            "code": "tls_verification_failed",
                            "message": f"Ошибка TLS ({exc}). Скопируйте ca.crt в папку client-app или включите dev-переключатель LAN TLS.",
                        }
                    },
                )
        except OSError as exc:
            if not headers_sent:
                self.send_json(
                    502,
                    {
                        "error": {
                            "code": "server_unreachable",
                            "message": f"Сервер {target_base} недоступен ({exc}). Проверьте IP ПК #1 и Брандмауэр (8443/TCP).",
                        }
                    },
                )
        finally:
            if conn is not None:
                try:
                    conn.close()
                except Exception:
                    pass


def main():
    global DEV_INSECURE_TLS
    parser = argparse.ArgumentParser(description="Cordova Client local proxy (Python 3)")
    parser.add_argument(
        "--dev-insecure-tls",
        action="store_true",
        help="Explicitly allow insecure TLS (when ca.crt is not loaded) and Authorization over http://",
    )
    args = parser.parse_args()
    DEV_INSECURE_TLS = bool(args.dev_insecure_tls)

    httpd = ThreadingHTTPServer((HOST, PORT), CordovaClientHandler)
    print(f"[OK] Cordova Client Proxy (Python 3) listening on http://{HOST}:{PORT}/", flush=True)
    if CA_CERT_PATH:
        print(f"[OK] Trusted local CA loaded: {CA_CERT_PATH}", flush=True)
    elif DEV_INSECURE_TLS:
        print("[!]  WARNING: --dev-insecure-tls enabled (TLS verification disabled and HTTP auth allowed).", flush=True)
    else:
        print("[OK] Strict TLS verification enabled (no ca.crt; pass --dev-insecure-tls only for local dev).", flush=True)
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        httpd.server_close()


if __name__ == "__main__":
    main()
