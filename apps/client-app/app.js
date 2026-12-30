'use strict';

(function () {
  const STORAGE_KEYS = {
    serverUrl: 'cordova.client.serverUrl',
    apiKey: 'cordova.client.apiKey',
    rememberKey: 'cordova.client.rememberKey',
    selectedModel: 'cordova.client.selectedModel',
    insecureTls: 'cordova.client.insecureTls',
    theme: 'cordova.client.theme',
  };

  const els = {
    proxyBadge: document.getElementById('proxyBadge'),
    themeToggleBtn: document.getElementById('themeToggleBtn'),
    fileProtocolBanner: document.getElementById('fileProtocolBanner'),
    openDashboardBtn: document.getElementById('openDashboardBtn'),
    serverUrlInput: document.getElementById('serverUrlInput'),
    checkHealthBtn: document.getElementById('checkHealthBtn'),
    healthStatus: document.getElementById('healthStatus'),
    insecureTlsRow: document.getElementById('insecureTlsRow'),
    insecureTlsCheckbox: document.getElementById('insecureTlsCheckbox'),
    apiKeyInput: document.getElementById('apiKeyInput'),
    toggleKeyBtn: document.getElementById('toggleKeyBtn'),
    rememberKeyCheckbox: document.getElementById('rememberKeyCheckbox'),
    modelSelect: document.getElementById('modelSelect'),
    refreshModelsBtn: document.getElementById('refreshModelsBtn'),
    modelMeta: document.getElementById('modelMeta'),
    maxTokensInput: document.getElementById('maxTokensInput'),
    temperatureInput: document.getElementById('temperatureInput'),
    linkBilling: document.getElementById('linkBilling'),
    linkKeys: document.getElementById('linkKeys'),
    linkNodes: document.getElementById('linkNodes'),
    metricStatus: document.getElementById('metricStatus'),
    metricTtft: document.getElementById('metricTtft'),
    metricTokens: document.getElementById('metricTokens'),
    metricSpeed: document.getElementById('metricSpeed'),
    metricReqId: document.getElementById('metricReqId'),
    errorBanner: document.getElementById('errorBanner'),
    messagesContainer: document.getElementById('messagesContainer'),
    chatForm: document.getElementById('chatForm'),
    promptInput: document.getElementById('promptInput'),
    sendBtn: document.getElementById('sendBtn'),
    stopBtn: document.getElementById('stopBtn'),
    clearChatBtn: document.getElementById('clearChatBtn'),
  };

  const state = {
    proxyMode: false,
    hasCaCert: false,
    models: [],
    history: [], // [{ role: 'user'|'assistant', content: string, meta?: string }]
    activeController: null,
  };

  function normalizeServerUrl(raw) {
    let s = String(raw || '').trim().replace(/\/+$/, '');
    if (!s) return '';
    if (!/^https?:\/\//i.test(s)) {
      s = 'https://' + s;
      if (!/:\d+$/.test(s)) {
        s += ':8443';
      }
    }
    return s;
  }

  function getServerUrl() {
    return normalizeServerUrl(els.serverUrlInput.value);
  }

  function updateDashboardLinks() {
    const base = getServerUrl() || 'https://127.0.0.1:8443';
    els.linkBilling.href = `${base}/dashboard/billing`;
    els.linkKeys.href = `${base}/dashboard/keys`;
    els.linkNodes.href = `${base}/dashboard/nodes`;
  }

  function showError(title, detail, actionHref, actionLabel) {
    els.errorBanner.textContent = '';
    const strong = document.createElement('strong');
    strong.textContent = title + ' ';
    els.errorBanner.appendChild(strong);
    els.errorBanner.appendChild(document.createTextNode(detail || ''));
    if (actionHref && actionLabel) {
      els.errorBanner.appendChild(document.createTextNode(' '));
      const a = document.createElement('a');
      a.href = actionHref;
      a.target = '_blank';
      a.rel = 'noopener noreferrer';
      a.appendChild(document.createTextNode(actionLabel));
      const svgNS = 'http://www.w3.org/2000/svg';
      const svg = document.createElementNS(svgNS, 'svg');
      svg.setAttribute('class', 'ic');
      svg.setAttribute('viewBox', '0 0 24 24');
      svg.setAttribute('fill', 'none');
      svg.setAttribute('stroke', 'currentColor');
      svg.setAttribute('stroke-width', '1.5');
      svg.setAttribute('stroke-linecap', 'round');
      svg.setAttribute('stroke-linejoin', 'round');
      svg.setAttribute('aria-hidden', 'true');
      const p1 = document.createElementNS(svgNS, 'path');
      p1.setAttribute('d', 'M7 17L17 7');
      const p2 = document.createElementNS(svgNS, 'path');
      p2.setAttribute('d', 'M8 7h9v9');
      svg.appendChild(p1);
      svg.appendChild(p2);
      a.appendChild(svg);
      els.errorBanner.appendChild(a);
    }
    els.errorBanner.classList.remove('hidden');
  }

  function clearError() {
    els.errorBanner.classList.add('hidden');
    els.errorBanner.textContent = '';
  }

  function describeCordovaError(code, rawMessage) {
    const base = getServerUrl() || 'https://127.0.0.1:8443';
    switch (code) {
      case 'spend_cap_exceeded':
        return {
          title: 'Превышен дневной лимит расходов API-ключа (spend_cap_exceeded):',
          detail: 'Лимит этого ключа на сегодня исчерпан. Увеличьте лимит или создайте новый ключ в дашборде.',
          href: `${base}/dashboard/keys`,
          label: 'Открыть /dashboard/keys',
        };
      case 'insufficient_funds':
        return {
          title: 'Недостаточно средств на балансе (insufficient_funds):',
          detail: 'Пополните тестовый баланс через Dev Deposit в реальном биллинге Cordova.',
          href: `${base}/dashboard/billing`,
          label: 'Открыть /dashboard/billing',
        };
      case 'unauthenticated':
        return {
          title: 'Ошибка авторизации (unauthenticated):',
          detail: 'API-ключ недействителен, отозван или не начинается с cvk_. Проверьте ключ в дашборде.',
          href: `${base}/dashboard/keys`,
          label: 'Открыть /dashboard/keys',
        };
      case 'forbidden':
        return {
          title: 'Доступ запрещён (forbidden):',
          detail: rawMessage || 'У API-ключа нет прав chat:write / models:read или модель не разрешена для ключа.',
          href: `${base}/dashboard/keys`,
          label: 'Проверить права ключа',
        };
      case 'no_capacity':
        return {
          title: 'Нет доступных GPU-нод для модели (no_capacity):',
          detail: 'Убедитесь, что на ПК #2 запущен Start-Cordova-Node.bat и нода привязана в статусе online.',
          href: `${base}/dashboard/nodes`,
          label: 'Открыть /dashboard/nodes',
        };
      case 'model_warming':
        return {
          title: 'Модель прогревается (model_warming):',
          detail: 'Нода загружает веса в VRAM. Подождите несколько секунд и повторите запрос.',
        };
      case 'rate_limited':
        return {
          title: 'Сработал rate limit (rate_limited):',
          detail: rawMessage || 'Слишком много запросов подряд. Повторите через несколько секунд.',
        };
      case 'tls_verification_failed':
        return {
          title: 'Ошибка проверки TLS-сертификата:',
          detail: rawMessage || 'Скопируйте ca.crt с ПК #1 в папку client-app или включите галочку self-signed LAN TLS.',
        };
      case 'server_unreachable':
        return {
          title: 'Сервер Cordova недоступен:',
          detail: rawMessage || 'Проверьте IP-адрес ПК #1, подключение к точке доступа Wi-Fi и порт 8443 в брандмауэре.',
        };
      default:
        return {
          title: code ? `Ошибка (${code}):` : 'Ошибка запроса:',
          detail: rawMessage || 'Не удалось выполнить запрос к серверу Cordova.',
        };
    }
  }

  function getProxyToken() {
    const meta = document.querySelector('meta[name="cordova-proxy-token"]');
    return meta ? (meta.getAttribute('content') || '').trim() : '';
  }

  function confirmHttpAuth(serverUrl) {
    if (!/^http:\/\//i.test(serverUrl)) return true;
    return window.confirm(
      `ВНИМАНИЕ: сервер ${serverUrl} использует незашифрованный HTTP.\nAPI-ключ (cvk_...) будет передан открытым текстом.\n\nПродолжить?`
    );
  }

  function buildRequestTarget(apiPath, extraHeaders) {
    const serverUrl = getServerUrl();
    if (!serverUrl) {
      throw new Error('Укажите URL сервера Cordova (например, https://192.168.43.10:8443).');
    }
    const headers = Object.assign({}, extraHeaders || {});
    if (state.proxyMode) {
      headers['X-Cordova-Target'] = serverUrl;
      const proxyToken = getProxyToken();
      if (proxyToken) {
        headers['X-Cordova-Proxy-Token'] = proxyToken;
      }
      return { url: `/proxy${apiPath}`, headers };
    }
    return { url: `${serverUrl}${apiPath}`, headers };
  }

  async function detectProxyMode() {
    if (window.location.protocol === 'file:') {
      els.fileProtocolBanner.classList.remove('hidden');
      els.proxyBadge.textContent = 'file:// (нет прокси — CORS риск)';
      els.proxyBadge.className = 'badge badge-warn';
      els.insecureTlsRow.classList.add('hidden');
      return;
    }

    try {
      const infoHeaders = {};
      const proxyToken = getProxyToken();
      if (proxyToken) {
        infoHeaders['X-Cordova-Proxy-Token'] = proxyToken;
      }
      const resp = await fetch('/proxy/info', { cache: 'no-store', headers: infoHeaders });
      if (resp.ok) {
        const info = await resp.json();
        if (info && info.proxyMode) {
          state.proxyMode = true;
          state.hasCaCert = Boolean(info.hasCaCert);
          if (info.defaultServerUrl && !els.serverUrlInput.value.trim()) {
            els.serverUrlInput.value = info.defaultServerUrl;
            updateDashboardLinks();
          }

          // Fail-closed: never auto-enable insecure TLS; proxy ignores header overrides anyway.
          els.insecureTlsCheckbox.checked = false;
          if (state.hasCaCert) {
            els.proxyBadge.textContent = `Локальный прокси (${info.runtime}) • TLS по ca.crt`;
            els.proxyBadge.className = 'badge badge-ok';
            els.insecureTlsCheckbox.disabled = true;
          } else if (info.allowInsecureLanTls) {
            els.proxyBadge.textContent = `Локальный прокси (${info.runtime}) • --dev-insecure-tls`;
            els.proxyBadge.className = 'badge badge-warn';
            els.insecureTlsCheckbox.checked = true;
            els.insecureTlsCheckbox.disabled = true;
          } else {
            els.proxyBadge.textContent = `Локальный прокси (${info.runtime}) • строгий TLS`;
            els.proxyBadge.className = 'badge badge-ok';
            els.insecureTlsCheckbox.disabled = true;
          }
          return;
        }
      }
    } catch {
      // Not served by proxy-server.js
    }

    els.proxyBadge.textContent = 'Прямой режим (без локального прокси)';
    els.proxyBadge.className = 'badge badge-warn';
    els.insecureTlsCheckbox.checked = false;
    els.insecureTlsRow.classList.add('hidden');
  }

  async function checkHealth() {
    clearError();
    els.healthStatus.textContent = 'Проверка...';
    els.healthStatus.className = 'status-inline';
    try {
      const req = buildRequestTarget('/healthz');
      const resp = await fetch(req.url, { headers: req.headers, cache: 'no-store' });
      const text = await resp.text();
      if (resp.ok) {
        els.healthStatus.textContent = 'Онлайн (/healthz OK)';
        els.healthStatus.className = 'status-inline ok';
      } else {
        let parsed = null;
        try { parsed = JSON.parse(text); } catch {}
        const code = parsed && parsed.error && parsed.error.code;
        const msg = (parsed && parsed.error && parsed.error.message) || `HTTP ${resp.status}`;
        els.healthStatus.textContent = `Ошибка HTTP ${resp.status}`;
        els.healthStatus.className = 'status-inline err';
        const d = describeCordovaError(code, msg);
        showError(d.title, d.detail, d.href, d.label);
      }
    } catch (err) {
      els.healthStatus.textContent = 'Нет связи';
      els.healthStatus.className = 'status-inline err';
      showError(
        'Ошибка подключения к /healthz:',
        `${err.message}. Если страница открыта не через Start-Cordova-Client.bat, браузер блокирует CORS/self-signed TLS.`
      );
    }
  }

  function updateSelectedModelMeta() {
    const id = els.modelSelect.value;
    const m = state.models.find((item) => item.id === id);
    if (!m) {
      els.modelMeta.textContent = 'Модель выбрана вручную. Нажмите «Обновить» для загрузки каталога с сервера.';
      return;
    }
    const availMap = {
      ready: 'READY (нода онлайн)',
      warming: 'WARMING (прогрев)',
      unavailable: 'UNAVAILABLE (нет онлайн-нод)',
    };
    const availText = availMap[m.availability] || m.availability || 'unknown';
    els.modelMeta.textContent =
      `Статус: ${availText} | Контекст: ${m.context_tokens} ток. | Макс. вывод: ${m.max_output_tokens} ток. | Цена (in/out per 1M): ${m.input_rate_piconero_per_million} / ${m.output_rate_piconero_per_million} piconero`;
  }

  async function refreshModels() {
    clearError();
    const apiKey = els.apiKeyInput.value.trim();
    if (!apiKey) {
      showError('Введите API-ключ:', 'Для запроса GET /v1/models требуется API-ключ формата cvk_... с правом models:read.');
      return;
    }
    const targetUrlForCheck = getServerUrl();
    if (!confirmHttpAuth(targetUrlForCheck)) {
      showError('Отправка отменена:', 'Передача API-ключа по незашифрованному http:// заблокирована пользователем.');
      return;
    }
    els.refreshModelsBtn.disabled = true;
    els.modelMeta.textContent = 'Загрузка моделей с сервера...';
    try {
      const req = buildRequestTarget('/v1/models', {
        Authorization: `Bearer ${apiKey}`,
      });
      const resp = await fetch(req.url, { headers: req.headers, cache: 'no-store' });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        const code = data && data.error && data.error.code;
        const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
        const d = describeCordovaError(code, msg);
        showError(d.title, d.detail, d.href, d.label);
        els.modelMeta.textContent = `Не удалось загрузить модели (HTTP ${resp.status}).`;
        return;
      }

      const list = Array.isArray(data.data) ? data.data : [];
      state.models = list;
      const prevSelected = els.modelSelect.value || localStorage.getItem(STORAGE_KEYS.selectedModel) || '';
      els.modelSelect.textContent = '';

      if (list.length === 0) {
        const opt = document.createElement('option');
        opt.value = 'cordova-chat-small-v1';
        opt.textContent = 'Нет моделей в каталоге';
        els.modelSelect.appendChild(opt);
      } else {
        for (const m of list) {
          const opt = document.createElement('option');
          opt.value = m.id;
          const tag = m.availability === 'ready' ? '● READY' : (m.availability === 'warming' ? '◐ WARMING' : '○ OFFLINE');
          opt.textContent = `${m.id}  [${tag}]`;
          els.modelSelect.appendChild(opt);
        }
        const stillExists = list.some((m) => m.id === prevSelected);
        if (stillExists) {
          els.modelSelect.value = prevSelected;
        } else {
          const firstReady = list.find((m) => m.availability === 'ready');
          els.modelSelect.value = firstReady ? firstReady.id : list[0].id;
        }
        localStorage.setItem(STORAGE_KEYS.selectedModel, els.modelSelect.value);
      }
      updateSelectedModelMeta();
    } catch (err) {
      showError('Ошибка загрузки моделей:', err.message);
      els.modelMeta.textContent = 'Ошибка сети при загрузке моделей.';
    } finally {
      els.refreshModelsBtn.disabled = false;
    }
  }

  function renderMessages() {
    els.messagesContainer.textContent = '';
    if (state.history.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'empty-state';
      const h3 = document.createElement('h3');
      h3.textContent = 'Готово к запуску реального стриминга';
      const p = document.createElement('p');
      p.textContent = 'Укажите URL сервера ПК #1, вставьте API-ключ cvk_..., нажмите «Обновить» для проверки статуса модели и выберите быстрый промпт или введите свой запрос ниже.';
      empty.appendChild(h3);
      empty.appendChild(p);
      els.messagesContainer.appendChild(empty);
      return;
    }

    for (const msg of state.history) {
      const box = document.createElement('article');
      box.className = `msg ${msg.role === 'user' ? 'msg-user' : 'msg-assistant'}`;

      const hdr = document.createElement('div');
      hdr.className = 'msg-header';
      const roleSpan = document.createElement('strong');
      roleSpan.textContent = msg.role === 'user' ? 'Пользователь (PC #3)' : `Cordova (${msg.model || 'LLM'})`;
      const timeSpan = document.createElement('span');
      timeSpan.textContent = msg.time || '';
      hdr.appendChild(roleSpan);
      hdr.appendChild(timeSpan);
      box.appendChild(hdr);

      const body = document.createElement('div');
      body.className = msg.streaming ? 'msg-body streaming' : 'msg-body';
      body.textContent = msg.content || (msg.streaming ? '' : '(пустой ответ)');
      box.appendChild(body);

      if (msg.meta) {
        const footer = document.createElement('div');
        footer.className = 'msg-footer';
        footer.textContent = msg.meta;
        box.appendChild(footer);
      }

      els.messagesContainer.appendChild(box);
    }
    els.messagesContainer.scrollTop = els.messagesContainer.scrollHeight;
  }

  function setBusy(busy) {
    els.sendBtn.disabled = busy;
    els.promptInput.disabled = busy;
    els.stopBtn.classList.toggle('hidden', !busy);
  }

  async function sendPrompt(promptText) {
    const content = String(promptText || '').trim();
    if (!content || state.activeController) return;

    clearError();
    const apiKey = els.apiKeyInput.value.trim();
    if (!apiKey) {
      showError('Введите API-ключ:', 'Вставьте API-ключ cvk_... из /dashboard/keys перед отправкой сообщения.');
      return;
    }
    const targetUrlForCheck = getServerUrl();
    if (!confirmHttpAuth(targetUrlForCheck)) {
      showError('Отправка отменена:', 'Передача API-ключа по незашифрованному http:// заблокирована пользователем.');
      return;
    }

    const modelId = els.modelSelect.value || 'cordova-chat-small-v1';
    const maxTokens = Math.max(16, Math.min(4096, parseInt(els.maxTokensInput.value, 10) || 512));
    const parsedTemp = parseFloat(els.temperatureInput.value);
    const temperature = Math.max(0, Math.min(2, Number.isFinite(parsedTemp) ? parsedTemp : 0.7));

    const nowLabel = new Date().toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    const userMsg = { role: 'user', content, time: nowLabel };
    const assistantMsg = { role: 'assistant', content: '', model: modelId, time: nowLabel, streaming: true, meta: '', failed: false };

    const messagesPayload = state.history
      .filter((m) => !m.failed && m.content && !m.content.startsWith('[Ошибка:'))
      .map((m) => ({ role: m.role, content: m.content }));
    messagesPayload.push({ role: 'user', content });
    state.history.push(userMsg);
    state.history.push(assistantMsg);
    renderMessages();
    const activeMsgBodies = els.messagesContainer.querySelectorAll('.msg-body');
    const activeBodyEl = activeMsgBodies.length > 0 ? activeMsgBodies[activeMsgBodies.length - 1] : null;

    const controller = new AbortController();
    state.activeController = controller;
    setBusy(true);

    els.metricStatus.textContent = 'Отправка...';
    els.metricTtft.textContent = '...';
    els.metricTokens.textContent = '...';
    els.metricSpeed.textContent = '...';
    els.metricReqId.textContent = '—';

    const tStart = performance.now();
    let ttftMs = null;
    let promptTokens = null;
    let completionTokens = null;
    let chunkCount = 0;
    let finishReason = '';
    let requestId = '';

    try {
      const req = buildRequestTarget('/v1/chat/completions', {
        Authorization: `Bearer ${apiKey}`,
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
      });

      // Exact contract fields accepted by Cordova's strict JSON decoder (openai_handlers.go)
      const bodyPayload = {
        model: modelId,
        messages: messagesPayload,
        max_tokens: maxTokens,
        temperature,
        stream: true,
        stream_options: { include_usage: true },
      };

      const resp = await fetch(req.url, {
        method: 'POST',
        headers: req.headers,
        body: JSON.stringify(bodyPayload),
        signal: controller.signal,
      });

      requestId = resp.headers.get('X-Request-ID') || '';
      if (requestId) {
        els.metricReqId.textContent = requestId;
      }

      if (!resp.ok) {
        const errData = await resp.json().catch(() => ({}));
        if (errData && errData.request_id) {
          requestId = errData.request_id;
          els.metricReqId.textContent = requestId;
        }
        const code = errData && errData.error && errData.error.code;
        const msg = (errData && errData.error && errData.error.message) || `HTTP ${resp.status}`;
        const d = describeCordovaError(code, msg);
        showError(d.title, d.detail, d.href, d.label);
        els.metricStatus.textContent = `Ошибка (${resp.status})`;
        assistantMsg.streaming = false;
        assistantMsg.failed = true;
        assistantMsg.content = `[Ошибка: ${code || resp.status}] ${msg}`;
        renderMessages();
        return;
      }

      if (!resp.body) {
        throw new Error('Браузер не поддерживает ReadableStream для SSE-ответа.');
      }

      els.metricStatus.textContent = 'Стриминг...';
      const reader = resp.body.getReader();
      const decoder = new TextDecoder('utf-8');
      let buffer = '';
      let streamErr = null;

      const processSseLine = (rawLine) => {
        const line = rawLine.trim();
        if (!line || line.startsWith(':')) return; // ignore blank & : heartbeat
        if (!line.startsWith('data:')) return;

        const dataStr = line.slice(5).trim();
        if (dataStr === '[DONE]') {
          return;
        }

        let parsed;
        try {
          parsed = JSON.parse(dataStr);
        } catch {
          return;
        }

        if (parsed.error) {
          streamErr = {
            code: parsed.error.code || 'stream_error',
            message: parsed.error.message || 'Ошибка во время стриминга',
          };
          if (parsed.request_id) {
            requestId = parsed.request_id;
            els.metricReqId.textContent = requestId;
          }
          return;
        }

        if (Array.isArray(parsed.choices) && parsed.choices.length > 0) {
          const ch = parsed.choices[0];
          if (ch.delta && typeof ch.delta.content === 'string' && ch.delta.content.length > 0) {
            if (ttftMs === null) {
              ttftMs = Math.round(performance.now() - tStart);
              els.metricTtft.textContent = `${ttftMs} мс`;
            }
            chunkCount += 1;
            assistantMsg.content += ch.delta.content;
            if (activeBodyEl) {
              activeBodyEl.textContent = assistantMsg.content;
              els.messagesContainer.scrollTop = els.messagesContainer.scrollHeight;
            } else {
              renderMessages();
            }
          }
          if (ch.finish_reason) {
            finishReason = ch.finish_reason;
          }
        }

        if (parsed.usage) {
          promptTokens = parsed.usage.prompt_tokens;
          completionTokens = parsed.usage.completion_tokens;
          els.metricTokens.textContent = `${promptTokens} / ${completionTokens} (всего ${parsed.usage.total_tokens})`;
        }
      };

      while (true) {
        const { value, done } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });

        const lines = buffer.split(/\r?\n/);
        buffer = lines.pop() || '';

        for (const rawLine of lines) {
          processSseLine(rawLine);
          if (streamErr) break;
        }
        if (streamErr) break;
      }

      if (!streamErr) {
        buffer += decoder.decode();
        if (buffer.trim()) {
          for (const rawLine of buffer.split(/\r?\n/)) {
            processSseLine(rawLine);
            if (streamErr) break;
          }
        }
      }

      const totalMs = Math.round(performance.now() - tStart);
      assistantMsg.streaming = false;

      if (streamErr) {
        const d = describeCordovaError(streamErr.code, streamErr.message);
        showError(d.title, d.detail, d.href, d.label);
        els.metricStatus.textContent = 'Ошибка стрима';
        assistantMsg.failed = true;
        assistantMsg.meta = `Прервано с ошибкой: ${streamErr.code} (${totalMs} мс)`;
      } else {
        els.metricStatus.textContent = 'Готово';
        const effectiveOut = completionTokens !== null ? completionTokens : chunkCount;
        const tps = totalMs > 0 && effectiveOut > 0 ? ((effectiveOut / totalMs) * 1000).toFixed(1) : '—';
        els.metricSpeed.textContent = `${(totalMs / 1000).toFixed(2)} с (${tps} ток/с)`;
        if (promptTokens === null) {
          els.metricTokens.textContent = `чанков: ${chunkCount}`;
        }
        const parts = [];
        if (ttftMs !== null) parts.push(`TTFT: ${ttftMs} мс`);
        parts.push(`Время: ${(totalMs / 1000).toFixed(2)} с`);
        if (promptTokens !== null) parts.push(`Токены: ${promptTokens} in / ${completionTokens} out`);
        if (finishReason) parts.push(`finish: ${finishReason}`);
        assistantMsg.meta = parts.join(' • ');
      }
      renderMessages();
    } catch (err) {
      assistantMsg.streaming = false;
      if (err && err.name === 'AbortError') {
        els.metricStatus.textContent = 'Отменено';
        assistantMsg.meta = 'Генерация остановлена пользователем (сервер отменил запрос и очистил KV-слот)';
      } else {
        els.metricStatus.textContent = 'Ошибка сети';
        showError(
          'Сетевая ошибка / разрыв соединения:',
          `${err.message}. Проверьте, что запущен локальный прокси (Start-Cordova-Client.bat) и сервер ПК #1 доступен.`
        );
        assistantMsg.failed = true;
        assistantMsg.content = assistantMsg.content || `[Сетевая ошибка: ${err.message}]`;
      }
      renderMessages();
    } finally {
      state.activeController = null;
      setBusy(false);
    }
  }

  function init() {
    // Restore saved non-secret settings
    const savedUrl = localStorage.getItem(STORAGE_KEYS.serverUrl);
    if (savedUrl) {
      els.serverUrlInput.value = savedUrl;
    } else {
      els.serverUrlInput.value = 'https://192.168.43.1:8443';
    }

    const rememberKey = localStorage.getItem(STORAGE_KEYS.rememberKey) === '1';
    els.rememberKeyCheckbox.checked = rememberKey;
    if (rememberKey) {
      els.apiKeyInput.value = localStorage.getItem(STORAGE_KEYS.apiKey) || '';
    } else {
      try {
        els.apiKeyInput.value = sessionStorage.getItem(STORAGE_KEYS.apiKey) || '';
      } catch {
        els.apiKeyInput.value = '';
      }
    }

    updateDashboardLinks();
    detectProxyMode();

    els.serverUrlInput.addEventListener('change', () => {
      const norm = getServerUrl();
      if (norm) {
        els.serverUrlInput.value = norm;
        localStorage.setItem(STORAGE_KEYS.serverUrl, norm);
      }
      updateDashboardLinks();
    });

    els.serverUrlInput.addEventListener('input', updateDashboardLinks);

    els.insecureTlsCheckbox.addEventListener('change', () => {
      localStorage.setItem(STORAGE_KEYS.insecureTls, els.insecureTlsCheckbox.checked ? '1' : '0');
    });

    els.rememberKeyCheckbox.addEventListener('change', () => {
      const keep = els.rememberKeyCheckbox.checked;
      localStorage.setItem(STORAGE_KEYS.rememberKey, keep ? '1' : '0');
      const val = els.apiKeyInput.value.trim();
      if (keep) {
        localStorage.setItem(STORAGE_KEYS.apiKey, val);
        try { sessionStorage.removeItem(STORAGE_KEYS.apiKey); } catch {}
      } else {
        localStorage.removeItem(STORAGE_KEYS.apiKey);
        try {
          if (val) sessionStorage.setItem(STORAGE_KEYS.apiKey, val);
          else sessionStorage.removeItem(STORAGE_KEYS.apiKey);
        } catch {}
      }
    });

    els.apiKeyInput.addEventListener('input', () => {
      const val = els.apiKeyInput.value.trim();
      if (els.rememberKeyCheckbox.checked) {
        localStorage.setItem(STORAGE_KEYS.apiKey, val);
      } else {
        try {
          if (val) sessionStorage.setItem(STORAGE_KEYS.apiKey, val);
          else sessionStorage.removeItem(STORAGE_KEYS.apiKey);
        } catch {}
      }
    });

    const THEME_LABELS = { auto: 'Тема: авто', light: 'Тема: светлая', dark: 'Тема: тёмная' };
    function applyTheme(mode) {
      if (mode === 'light' || mode === 'dark') {
        document.documentElement.setAttribute('data-theme', mode);
        try {
          localStorage.setItem(STORAGE_KEYS.theme, mode);
        } catch {
          // Ignore storage errors in restricted contexts
        }
      } else {
        document.documentElement.removeAttribute('data-theme');
        try {
          localStorage.removeItem(STORAGE_KEYS.theme);
        } catch {
          // Ignore storage errors in restricted contexts
        }
        mode = 'auto';
      }
      if (els.themeToggleBtn) {
        els.themeToggleBtn.textContent = THEME_LABELS[mode];
      }
      return mode;
    }

    let savedTheme = 'auto';
    try {
      savedTheme = localStorage.getItem(STORAGE_KEYS.theme) || 'auto';
    } catch {
      savedTheme = 'auto';
    }
    let currentTheme = applyTheme(savedTheme);
    if (els.themeToggleBtn) {
      els.themeToggleBtn.addEventListener('click', () => {
        const next = currentTheme === 'auto' ? 'light' : currentTheme === 'light' ? 'dark' : 'auto';
        currentTheme = applyTheme(next);
      });
    }

    els.toggleKeyBtn.addEventListener('click', () => {
      const reveal = els.apiKeyInput.type === 'password';
      els.apiKeyInput.type = reveal ? 'text' : 'password';
      els.toggleKeyBtn.setAttribute('aria-pressed', reveal ? 'true' : 'false');
    });

    els.openDashboardBtn.addEventListener('click', () => {
      const base = getServerUrl();
      if (!base) {
        showError('Укажите URL сервера:', 'Введите адрес ПК #1 (например, https://192.168.43.10:8443).');
        return;
      }
      window.open(`${base}/dashboard`, '_blank', 'noopener,noreferrer');
    });

    els.checkHealthBtn.addEventListener('click', checkHealth);
    els.refreshModelsBtn.addEventListener('click', refreshModels);

    els.modelSelect.addEventListener('change', () => {
      localStorage.setItem(STORAGE_KEYS.selectedModel, els.modelSelect.value);
      updateSelectedModelMeta();
    });

    els.chatForm.addEventListener('submit', (ev) => {
      ev.preventDefault();
      const text = els.promptInput.value;
      if (!text.trim()) return;
      els.promptInput.value = '';
      sendPrompt(text);
    });

    els.promptInput.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' && !ev.shiftKey) {
        ev.preventDefault();
        const text = els.promptInput.value;
        if (!text.trim()) return;
        els.promptInput.value = '';
        sendPrompt(text);
      }
    });

    els.stopBtn.addEventListener('click', () => {
      if (state.activeController) {
        state.activeController.abort();
      }
    });

    els.clearChatBtn.addEventListener('click', () => {
      if (state.activeController) return;
      state.history = [];
      clearError();
      renderMessages();
    });

    document.querySelectorAll('.chip[data-prompt]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const prompt = btn.getAttribute('data-prompt') || '';
        if (state.activeController || !prompt) return;
        clearError();
        els.promptInput.value = prompt;
        els.promptInput.focus();
        els.promptInput.setSelectionRange(prompt.length, prompt.length);
      });
    });

    renderMessages();
  }

  init();
})();
