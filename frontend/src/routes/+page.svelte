<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
</script>

<section class="hero-split" aria-labelledby="hero-heading">
	<div class="hero-copy">
		<h1 id="hero-heading" class="hero-title">Community-hosted LLM inference, metered in piconero</h1>
		<p class="hero-sub">
			An OpenAI-compatible chat completions gateway backed by independent GPU nodes and settled in whole Monero piconero (XMR).
			Buy inference via API keys or earn owner share by contributing online capacity.
		</p>
		<div class="hero-actions">
			<a class="btn" href="/register">Create account</a>
			<a class="btn sec" href="/login">Sign in</a>
			<a class="hero-link" href="/docs">Read documentation</a>
		</div>
		<div class="hero-specs" aria-label="Network architecture highlights">
			<div>
				<div class="hero-spec-val">OpenAI v1</div>
				<div class="hero-spec-lbl">Drop-in /v1/chat/completions</div>
			</div>
			<div>
				<div class="hero-spec-val">1e12 piconero</div>
				<div class="hero-spec-lbl">Integer ledger settlement</div>
			</div>
			<div>
				<div class="hero-spec-val">KV wipe</div>
				<div class="hero-spec-lbl">Cleared after every request</div>
			</div>
		</div>
	</div>

	<aside class="ledger-preview" aria-label="Example metered inference settlement">
		<div class="ledger-preview-head">
			<span class="ledger-preview-route">
				<span class="ledger-preview-method">POST</span>
				<span>/v1/chat/completions</span>
			</span>
			<span class="badge ok">
				<span class="live-dot ok" aria-hidden="true"></span>
				settled
			</span>
		</div>

		<div class="ledger-preview-grid">
			<div class="ledger-cell">
				<div class="ledger-cell-lbl">Model</div>
				<div class="ledger-cell-val">cordova-chat-small-v1</div>
			</div>
			<div class="ledger-cell">
				<div class="ledger-cell-lbl">Settled charge</div>
				<div class="ledger-cell-val accent">0.00001840 XMR</div>
			</div>
			<div class="ledger-cell">
				<div class="ledger-cell-lbl">Tokens (in / out)</div>
				<div class="ledger-cell-val">142 / 318</div>
			</div>
			<div class="ledger-cell">
				<div class="ledger-cell-lbl">Time to first token</div>
				<div class="ledger-cell-val">184 ms</div>
			</div>
		</div>

		<div class="ledger-steps">
			<div class="ledger-step">
				<span class="ledger-step-left">
					<span class="live-dot ok" aria-hidden="true"></span>
					<span>Reserve spend bucket before routing</span>
				</span>
				<span class="ledger-step-meta">atomic Lua</span>
			</div>
			<div class="ledger-step">
				<span class="ledger-step-left">
					<span class="live-dot ok" aria-hidden="true"></span>
					<span>Stream SSE tokens &amp; meter exact output</span>
				</span>
				<span class="ledger-step-meta">46.2 tok/s</span>
			</div>
			<div class="ledger-step">
				<span class="ledger-step-left">
					<span class="live-dot ok" aria-hidden="true"></span>
					<span>Refund unused reserve &amp; wipe node KV slot</span>
				</span>
				<span class="ledger-step-meta">UTC logged</span>
			</div>
		</div>
	</aside>
</section>

<PrivacyNotice />
