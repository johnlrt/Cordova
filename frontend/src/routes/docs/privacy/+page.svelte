<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
</script>

<p><a href="/docs">← Documentation index</a></p>
<h1>Privacy &amp; Threat Model Limits</h1>

<PrivacyNotice />

<div class="card">
	<h2>What Every Entity Sees</h2>
	<ul>
		<li><strong>Serving community node:</strong> Receives prompt token IDs and executes generation locally in plaintext RAM; Cordova cannot technically prevent a node operator from copying prompts or outputs on consumer hardware.</li>
		<li><strong>Verification sampling (1%):</strong> Up to 1% of traffic may be sampled as disclosed verification work against a second community node to detect output tampering or model substitution.</li>
		<li><strong>Central gateway &amp; trusted tokenizer:</strong> Process request messages strictly in memory to validate OpenAI schemas, tokenize input, route attempts, and enforce limits. Prompts, outputs, and token IDs are never written to Redis, Kafka, logs, trace payloads, tokenizer caches, or encrypted backups.</li>
		<li><strong>Model &amp; chain peers:</strong> Upstream artifact hosts observe node model downloads; the trusted Monero daemon observes wallet RPC chain sync traffic.</li>
	</ul>
</div>

<div class="card">
	<h2>What Is Persisted</h2>
	<ul>
		<li><strong>Stored metadata &amp; ledger:</strong> Account ID, pseudonymized financial postings (piconero amounts), per-request token counts, request status, latency, and node reliability metrics.</li>
		<li><strong>Never persisted:</strong> Chat messages, prompt text, token ID arrays, assistant completion text, or session replay recordings.</li>
		<li><strong>Retention &amp; deletion (v1):</strong> Account keys, nodes, and browser sessions revoke immediately on request. Non-financial profile fields can be removed via operator verification within 30 days, while pseudonymous financial ledger records remain for mandatory audit retention until backup rotation expiry.</li>
	</ul>
</div>
