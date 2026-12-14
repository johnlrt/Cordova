<script lang="ts">
	let {
		title,
		secret,
		onDismiss
	}: {
		title: string;
		secret: string;
		onDismiss: () => void;
	} = $props();

	let copied = $state(false);
	let copyErr = $state('');

	async function copySecret() {
		copyErr = '';
		try {
			await navigator.clipboard.writeText(secret);
			copied = true;
		} catch {
			copyErr = 'Clipboard access failed; select and copy the text manually.';
		}
	}
</script>

<div class="card warn" role="region" aria-label={title} data-testid="secret-reveal">
	<div class="row" style="justify-content: space-between; align-items: center;">
		<strong>{title}</strong>
		<span class="badge warn">Shown once in memory</span>
	</div>
	<p class="mut" style="margin: 6px 0;">
		Store this credential now. It cannot be retrieved again after you close this panel or leave the page.
	</p>
	<pre class="mono" data-testid="secret-value">{secret}</pre>
	{#if copyErr}
		<p class="bad">{copyErr}</p>
	{/if}
	<div class="row" style="margin-top: 8px;">
		<button type="button" onclick={copySecret}>{copied ? 'Copied' : 'Copy secret'}</button>
		<button type="button" class="sec" onclick={onDismiss}>I have saved it — hide secret</button>
	</div>
</div>
