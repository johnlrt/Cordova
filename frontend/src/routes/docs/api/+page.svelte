<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';

	const curlExample = `curl -sS -N https://localhost:8443/v1/chat/completions \\
  -H "Authorization: Bearer cvk_YOUR_PLACEHOLDER_KEY" \\
  -H "Content-Type: application/json" \\
  -H "Idempotency-Key: req-example-001" \\
  -d '{
    "model": "cordova-chat-small-v1",
    "stream": true,
    "stream_options": { "include_usage": true },
    "max_tokens": 256,
    "temperature": 0.7,
    "top_p": 0.95,
    "messages": [
      { "role": "system", "content": "Be concise." },
      { "role": "user", "content": "Summarize why piconero billing avoids floats." }
    ]
  }'`;

	const tsExample = `const res = await fetch("https://localhost:8443/v1/chat/completions", {
  method: "POST",
  headers: {
    "Authorization": "Bearer cvk_YOUR_PLACEHOLDER_KEY",
    "Content-Type": "application/json"
  },
  body: JSON.stringify({
    model: "cordova-chat-small-v1",
    messages: [{ role: "user", content: "Hello!" }],
    max_tokens: 128
  })
});
const data = await res.json();
console.log(res.headers.get("X-Request-ID"), data.choices[0].message.content);`;
</script>

<p><a href="/docs">← Documentation index</a></p>
<h1>OpenAI-Compatible API Reference</h1>

<PrivacyNotice compact />

<div class="card">
	<h2>Endpoints &amp; Authentication</h2>
	<ul>
		<li><strong>Base URL:</strong> <code>/v1</code></li>
		<li><strong>Header:</strong> <code>Authorization: Bearer cvk_...</code></li>
		<li><strong>Catalog:</strong> <code>GET /v1/models</code> (returns <code>cordova-chat-small-v1</code> with availability <code>ready</code>, <code>warming</code>, or <code>unavailable</code>)</li>
		<li><strong>Chat completions:</strong> <code>POST /v1/chat/completions</code> (strict 1 MiB max body size)</li>
		<li><strong>Request metadata lookup:</strong> <code>GET /api/requests/&#123;id&#125;</code> using <code>X-Request-ID</code></li>
	</ul>
</div>

<div class="card">
	<h2>Supported Request Subset (v1)</h2>
	<ul>
		<li><strong>Messages:</strong> 1–128 items, roles <code>system | user | assistant</code>, at least one <code>user</code> turn, valid UTF-8 up to 256 KiB per field.</li>
		<li><strong>Parameters:</strong> <code>model</code>, <code>messages</code>, <code>max_tokens</code> (1–2048), <code>temperature</code> ([0, 2]), <code>top_p</code> ((0, 1]), <code>stop</code> (string or up to 4 strings &le; 128 bytes), <code>seed</code>, <code>n</code> (must equal 1), <code>stream</code>, <code>stream_options.include_usage</code>, <code>user</code> (discarded immediately).</li>
		<li><strong>Rejected parameters:</strong> Unknown parameters (including <code>tools</code>, <code>functions</code>, <code>logprobs</code>, or <code>n != 1</code>) fail with HTTP 400 <code>unsupported_parameter</code>.</li>
		<li><strong>Idempotency limitation:</strong> Sending <code>Idempotency-Key</code> rejects mismatched payloads (400 <code>invalid_request</code>), concurrent in-flight duplicates (409 <code>conflict</code>), or completed replay attempts (409 <code>replay_unavailable</code> without response storage; inspect metadata via <code>GET /api/requests/&#123;original_request_id&#125;</code>).</li>
	</ul>
</div>

<div class="card">
	<h2>Examples (Placeholder Secrets Only)</h2>
	<h3>curl (SSE streaming)</h3>
	<pre class="mono">{curlExample}</pre>
	<h3>TypeScript (fetch)</h3>
	<pre class="mono">{tsExample}</pre>
</div>
