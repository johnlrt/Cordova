<script lang="ts">
	import { sessionStore } from '$lib/state/session.svelte';
</script>

{#if sessionStore.incident}
	<div class="card err-box" role="alert">
		<div class="row" style="justify-content: space-between; align-items: center;">
			<div>
				<strong>Service Notice:</strong> {sessionStore.incident.message}
				{#if sessionStore.incident.requestId}
					<span class="mut"> · Request ID: <code class="mono">{sessionStore.incident.requestId}</code></span>
				{/if}
				<span class="mut"> · <a href="/docs/troubleshooting">Troubleshooting</a></span>
			</div>
			<button type="button" class="sec" onclick={() => sessionStore.dismissIncident()}>Dismiss</button>
		</div>
	</div>
{/if}
