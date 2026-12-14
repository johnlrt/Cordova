<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
</script>

<h1>Cordova Documentation</h1>
<p class="mut">Public operator, API consumer, and community node runner reference (v1).</p>

<PrivacyNotice compact />

<div class="grid">
	<div class="card">
		<h2><a href="/docs/api">OpenAI API &amp; Models</a></h2>
		<p class="mut">Base URL, authentication, <code>cordova-chat-small-v1</code> parameters, SSE streaming, idempotency, and request status lookup.</p>
	</div>
	<div class="card">
		<h2><a href="/docs/node-setup">Node Runner Setup (cordova-node)</a></h2>
		<p class="mut">Linux, macOS, and Windows installation paths, enrollment, SOCKS5h remote-DNS proxy flags, and clean shutdown.</p>
	</div>
	<div class="card">
		<h2><a href="/docs/privacy">Privacy &amp; Threat Model</a></h2>
		<p class="mut">Plaintext community-node exposure, RAM-only server handling, 1% second-node sampling, and retention boundaries.</p>
	</div>
	<div class="card">
		<h2><a href="/docs/billing">Billing, Piconero &amp; Payouts</a></h2>
		<p class="mut">Exact integer piconero accounting, reservation/refund lifecycle, 10-confirmation Monero deposits, 24h maturity, and 6h batches.</p>
	</div>
	<div class="card">
		<h2><a href="/docs/troubleshooting">Troubleshooting &amp; Safe Error Codes</a></h2>
		<p class="mut">HTTP and WebSocket safe error codes, warming vs unavailable models, slow nodes, and under-reconciliation payouts.</p>
	</div>
</div>
