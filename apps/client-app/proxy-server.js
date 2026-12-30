#!/usr/bin/env node
'use strict';

// Zero-dependency local static server + unbuffered SSE reverse proxy for Cordova Client App (PC #3).
// Eliminates browser CORS preflight blocks and self-signed LAN TLS fetch errors while keeping
// all requests talking directly to the real Cordova control plane (/healthz, /v1/models, /v1/chat/completions).

const http = require('node:http');
const https = require('node:https');
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const APP_DIR = __dirname;
const HOST = '127.0.0.1';
const PORT = parseInt(process.env.CORDOVA_CLIENT_PORT || '4173', 10) || 4173;
const DEFAULT_SERVER = (process.env.CORDOVA_DEFAULT_SERVER || '').trim().replace(/\/+$/, '');
const DEV_INSECURE_TLS = process.argv.includes('--dev-insecure-tls');
const MAX_BODY_BYTES = 1024 * 1024;
const SECURITY_HEADERS = {
  'Content-Security-Policy': "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' https: http://127.0.0.1:* http://localhost:*; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'",
  'X-Content-Type-Options': 'nosniff',
  'X-Frame-Options': 'DENY',
  'Referrer-Policy': 'no-referrer',
};
const SESSION_TOKEN = crypto.randomBytes(32).toString('hex');
const SESSION_TOKEN_BUF = Buffer.from(SESSION_TOKEN, 'utf8');
const ALLOWED_HOSTS = new Set([`127.0.0.1:${PORT}`, `localhost:${PORT}`]);
const ALLOWED_ORIGINS = new Set([`http://127.0.0.1:${PORT}`, `http://localhost:${PORT}`]);

let caCertPath = (process.env.CORDOVA_CA_CERT || '').trim();
let caCertPem = null;

if (caCertPath && fs.existsSync(caCertPath)) {
  try {
    caCertPem = fs.readFileSync(caCertPath);
  } catch (err) {
    console.warn(`[WARN] Не удалось прочитать CORDOVA_CA_CERT (${caCertPath}): ${err.message}`);
    caCertPath = '';
  }
} else {
  const localCa = path.join(APP_DIR, 'ca.crt');
  if (fs.existsSync(localCa)) {
    try {
      caCertPem = fs.readFileSync(localCa);
      caCertPath = localCa;
    } catch {
      caCertPath = '';
    }
  } else {
    caCertPath = '';
  }
}

const STATIC_FILES = new Map([
  ['/', { file: 'index.html', mime: 'text/html; charset=utf-8' }],
  ['/index.html', { file: 'index.html', mime: 'text/html; charset=utf-8' }],
  ['/app.js', { file: 'app.js', mime: 'application/javascript; charset=utf-8' }],
  ['/styles.css', { file: 'styles.css', mime: 'text/css; charset=utf-8' }],
]);

const ALLOWED_PROXY_ENDPOINTS = new Set([
  'GET /healthz',
  'GET /v1/models',
  'POST /v1/chat/completions',
]);

function sendJson(res, statusCode, payload) {
  const body = JSON.stringify(payload);
  res.writeHead(statusCode, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    ...SECURITY_HEADERS,
    'Content-Length': Buffer.byteLength(body),
  });
  res.end(body);
}

function validateLocalRequest(req, res, requireToken) {
  const host = String(req.headers.host || '').trim().toLowerCase();
  if (!ALLOWED_HOSTS.has(host)) {
    sendJson(res, 403, { error: { code: 'forbidden', message: 'Invalid Host header' } });
    return false;
  }
  const sfs = String(req.headers['sec-fetch-site'] || '').trim().toLowerCase();
  if (sfs === 'cross-site') {
    sendJson(res, 403, { error: { code: 'forbidden', message: 'Cross-site requests are forbidden' } });
    return false;
  }
  const origin = String(req.headers.origin || '').trim().toLowerCase();
  if (origin && !ALLOWED_ORIGINS.has(origin)) {
    sendJson(res, 403, { error: { code: 'forbidden', message: 'Invalid Origin header' } });
    return false;
  }
  if (requireToken) {
    const provided = String(req.headers['x-cordova-proxy-token'] || '').trim();
    const providedBuf = Buffer.from(provided, 'utf8');
    if (
      providedBuf.length !== SESSION_TOKEN_BUF.length ||
      !crypto.timingSafeEqual(providedBuf, SESSION_TOKEN_BUF)
    ) {
      sendJson(res, 403, { error: { code: 'forbidden', message: 'Missing or invalid X-Cordova-Proxy-Token' } });
      return false;
    }
  }
  return true;
}

function parseStrictTargetBase(rawTarget) {
  if (!rawTarget || rawTarget.includes('?') || rawTarget.includes('#')) {
    return null;
  }
  let parsed;
  try {
    parsed = new URL(rawTarget);
  } catch {
    return null;
  }
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
    return null;
  }
  if (parsed.username !== '' || parsed.password !== '') {
    return null;
  }
  if (parsed.search !== '' || parsed.hash !== '') {
    return null;
  }
  if (parsed.pathname !== '' && parsed.pathname !== '/') {
    return null;
  }
  if (!parsed.hostname) {
    return null;
  }
  return parsed;
}

function handleProxyRequest(req, res, upstreamPath) {
  if (!validateLocalRequest(req, res, true)) {
    return;
  }
  const endpointKey = `${req.method} ${upstreamPath}`;
  if (!ALLOWED_PROXY_ENDPOINTS.has(endpointKey)) {
    return sendJson(res, 403, {
      error: {
        code: 'forbidden',
        message: `${endpointKey} is not allowed by local demo proxy`,
      },
    });
  }

  const rawTarget = String(req.headers['x-cordova-target'] || DEFAULT_SERVER || '').trim();
  if (!rawTarget) {
    return sendJson(res, 400, {
      error: {
        code: 'invalid_request',
        message: 'Не указан URL сервера Cordova (X-Cordova-Target).',
      },
    });
  }

  const baseUrl = parseStrictTargetBase(rawTarget);
  if (!baseUrl) {
    return sendJson(res, 400, {
      error: {
        code: 'invalid_request',
        message: `Некорректный URL сервера (допускается только scheme://host[:port]): ${rawTarget}`,
      },
    });
  }

  const targetUrl = new URL(upstreamPath, baseUrl.origin);
  const isHttps = targetUrl.protocol === 'https:';

  if (!isHttps && req.headers.authorization && !DEV_INSECURE_TLS) {
    return sendJson(res, 403, {
      error: {
        code: 'insecure_transport_blocked',
        message: 'Отправка Authorization по незашифрованному http:// заблокирована. Используйте https:// или запустите прокси с флагом --dev-insecure-tls.',
      },
    });
  }

  // Never honor X-Cordova-Insecure-Tls from HTTP headers; only explicit CLI flag when no ca.crt is loaded.
  const allowInsecureTls = Boolean(DEV_INSECURE_TLS && !caCertPem);
  const transport = isHttps ? https : http;

  const forwardHeaders = {
    Host: targetUrl.host,
    Accept: req.headers.accept || '*/*',
  };
  if (req.headers.authorization) {
    forwardHeaders.Authorization = req.headers.authorization;
  }
  if (req.headers['content-type']) {
    forwardHeaders['Content-Type'] = req.headers['content-type'];
  }
  if (req.headers['content-length'] !== undefined) {
    const rawCl = String(req.headers['content-length']).trim();
    if (!/^\d+$/.test(rawCl)) {
      return sendJson(res, 400, { error: { code: 'invalid_request', message: 'Invalid Content-Length' } });
    }
    const cl = Number.parseInt(rawCl, 10);
    if (!Number.isSafeInteger(cl) || cl < 0) {
      return sendJson(res, 400, { error: { code: 'invalid_request', message: 'Invalid Content-Length' } });
    }
    if (cl > MAX_BODY_BYTES) {
      return sendJson(res, 413, { error: { code: 'payload_too_large', message: 'Request body exceeds 1 MiB limit' } });
    }
    forwardHeaders['Content-Length'] = String(cl);
  }
  if (req.headers['idempotency-key']) {
    forwardHeaders['Idempotency-Key'] = req.headers['idempotency-key'];
  }

  const reqOpts = {
    protocol: targetUrl.protocol,
    hostname: targetUrl.hostname,
    port: targetUrl.port || (isHttps ? 443 : 80),
    path: targetUrl.pathname,
    method: req.method,
    headers: forwardHeaders,
    timeout: 160000,
  };

  if (isHttps) {
    if (caCertPem) {
      reqOpts.ca = caCertPem;
      reqOpts.rejectUnauthorized = true;
    } else if (allowInsecureTls) {
      reqOpts.rejectUnauthorized = false;
    } else {
      reqOpts.rejectUnauthorized = true;
    }
  }

  const startedAt = Date.now();
  const upstreamReq = transport.request(reqOpts, (upstreamRes) => {
    const outHeaders = {
      'Cache-Control': 'no-store',
      'X-Accel-Buffering': 'no',
      ...SECURITY_HEADERS,
    };
    const passHeaders = ['content-type', 'x-request-id', 'retry-after'];
    for (const h of passHeaders) {
      if (upstreamRes.headers[h]) {
        outHeaders[h] = upstreamRes.headers[h];
      }
    }
    res.writeHead(upstreamRes.statusCode || 502, outHeaders);
    if (typeof res.flushHeaders === 'function') {
      res.flushHeaders();
    }

    upstreamRes.on('data', (chunk) => {
      if (res.writableEnded) return;
      if (!res.write(chunk)) {
        upstreamRes.pause();
        res.once('drain', () => upstreamRes.resume());
      }
    });
    upstreamRes.on('end', () => {
      if (!res.writableEnded) {
        res.end();
      }
      const ms = Date.now() - startedAt;
      console.log(`[PROXY] ${req.method} ${targetUrl.href} -> ${upstreamRes.statusCode} (${ms} ms)`);
    });
    upstreamRes.on('error', (err) => {
      console.error(`[PROXY] Upstream stream error: ${err.message}`);
      if (!res.writableEnded) {
        res.end();
      }
    });
  });

  upstreamReq.on('timeout', () => {
    upstreamReq.destroy(new Error('Upstream timeout (160s)'));
  });

  upstreamReq.on('error', (err) => {
    console.error(`[PROXY] ${req.method} ${targetUrl.href} FAILED: ${err.code || ''} ${err.message}`);
    if (res.headersSent) {
      if (!res.writableEnded) res.end();
      return;
    }
    let code = 'proxy_upstream_error';
    let hint = err.message;
    if (/CERT|TLS|SSL|UNABLE_TO_VERIFY|SELF_SIGNED|DEPTH_ZERO|HOSTNAME|IP/i.test(String(err.code || '') + ' ' + err.message)) {
      code = 'tls_verification_failed';
      hint = `Ошибка проверки TLS-сертификата (${err.code || err.message}). Скопируйте ca.crt с ПК #1 в папку client-app или включите dev-переключатель «Принимать self-signed LAN TLS».`;
    } else if (err.code === 'ECONNREFUSED' || err.code === 'EHOSTUNREACH' || err.code === 'ETIMEDOUT') {
      code = 'server_unreachable';
      hint = `Сервер ${rawTarget} недоступен (${err.code}). Проверьте IP ПК #1, Wi-Fi точку доступа и Брандмауэр Windows (порт 8443/TCP).`;
    }
    sendJson(res, 502, {
      error: {
        code,
        message: hint,
      },
    });
  });

  // Cancel upstream request if browser aborts stream (e.g. Stop button -> frees node KV slot!)
  res.on('close', () => {
    if (!res.writableEnded) {
      upstreamReq.destroy();
    }
  });

  let receivedBytes = 0;
  let abortedForSize = false;
  req.on('data', (chunk) => {
    if (abortedForSize) return;
    receivedBytes += chunk.length;
    if (receivedBytes > MAX_BODY_BYTES) {
      abortedForSize = true;
      upstreamReq.destroy();
      if (!res.headersSent) {
        sendJson(res, 413, { error: { code: 'payload_too_large', message: 'Request body exceeds 1 MiB limit' } });
      } else if (!res.writableEnded) {
        res.end();
      }
      req.destroy();
      return;
    }
    if (!upstreamReq.write(chunk)) {
      req.pause();
      upstreamReq.once('drain', () => req.resume());
    }
  });
  req.on('end', () => {
    if (!abortedForSize) {
      upstreamReq.end();
    }
  });
  req.on('error', () => {
    upstreamReq.destroy();
  });
}

const server = http.createServer((req, res) => {
  const parsed = new URL(req.url || '/', `http://${HOST}:${PORT}`);
  const pathname = parsed.pathname;

  if (pathname === '/proxy/info' && req.method === 'GET') {
    if (!validateLocalRequest(req, res, true)) {
      return;
    }
    return sendJson(res, 200, {
      proxyMode: true,
      runtime: 'node',
      hasCaCert: Boolean(caCertPem),
      caCertPath: caCertPath || null,
      allowInsecureLanTls: Boolean(DEV_INSECURE_TLS && !caCertPem),
      defaultServerUrl: DEFAULT_SERVER,
    });
  }

  if (pathname.startsWith('/proxy/')) {
    const upstreamPath = pathname.slice('/proxy'.length);
    return handleProxyRequest(req, res, upstreamPath);
  }

  if (!validateLocalRequest(req, res, false)) {
    return;
  }

  if (req.method !== 'GET' && req.method !== 'HEAD') {
    res.writeHead(405, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('Method Not Allowed');
    return;
  }

  const entry = STATIC_FILES.get(pathname);
  if (!entry) {
    res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('Not Found');
    return;
  }

  const filePath = path.join(APP_DIR, entry.file);
  fs.readFile(filePath, (err, data) => {
    if (err) {
      res.writeHead(500, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('Failed to read static file');
      return;
    }
    let payload = data;
    if (entry.file === 'index.html') {
      let html = data.toString('utf8');
      const metaTag = `  <meta name="cordova-proxy-token" content="${SESSION_TOKEN}">\n</head>`;
      if (html.includes('</head>')) {
        html = html.replace('</head>', metaTag);
      }
      payload = Buffer.from(html, 'utf8');
    }
    res.writeHead(200, {
      'Content-Type': entry.mime,
      'Cache-Control': 'no-store',
      ...SECURITY_HEADERS,
      'Content-Length': payload.length,
    });
    if (req.method === 'HEAD') {
      res.end();
    } else {
      res.end(payload);
    }
  });
});

server.listen(PORT, HOST, () => {
  console.log(`[OK] Cordova Client Proxy (Node.js) listening on http://${HOST}:${PORT}/`);
  if (caCertPem) {
    console.log(`[OK] Trusted local CA loaded: ${caCertPath}`);
  } else if (DEV_INSECURE_TLS) {
    console.log('[!]  WARNING: --dev-insecure-tls enabled (TLS verification disabled and HTTP auth allowed).');
  } else {
    console.log('[OK] Strict TLS verification enabled (no ca.crt; pass --dev-insecure-tls only for local dev).');
  }
  console.log('     Press Ctrl+C to stop.');
});
