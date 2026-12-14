<script lang="ts">
	import { PRIVACY_NOTICE_TEXT, PRIVACY_NOTICE_VERSION } from '$lib/types';

	let { compact = false }: { compact?: boolean } = $props();
</script>

<div class="card warn" role="region" aria-label="Plaintext privacy notice">
	<div class="row" style="justify-content: space-between; align-items: center; margin-bottom: 6px;">
		<strong>Plaintext Processing Disclosure</strong>
		<span class="badge warn">{PRIVACY_NOTICE_VERSION}</span>
	</div>
	<p style="margin: 0;">{PRIVACY_NOTICE_TEXT}</p>
	{#if !compact}
		<p class="mut" style="margin: 8px 0 0 0;">
			The central gateway and trusted tokenizer also process request content in memory; TLS secures transport only.
			See <a href="/docs/privacy">Privacy &amp; Threat Model</a> for full details.
		</p>
	{/if}
</div>
