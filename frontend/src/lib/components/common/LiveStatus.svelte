<script lang="ts">
	import { onMount } from 'svelte';
	import { subscribeLiveState } from '$lib/live';
	import type { LiveConnectionState } from '$lib/types';

	let status = $state<LiveConnectionState>('offline');

	onMount(() => {
		return subscribeLiveState((next) => {
			status = next;
		});
	});

	const labels: Record<LiveConnectionState, { text: string; cls: string }> = {
		connected: { text: 'Live: connected', cls: 'ok' },
		connecting: { text: 'Live: connecting…', cls: '' },
		reconnecting: { text: 'Live: reconnecting (polling fallback)', cls: 'warn' },
		paused: { text: 'Live: paused (tab hidden)', cls: '' },
		offline: { text: 'Live: polling', cls: '' }
	};
</script>

<div class="badge {labels[status].cls}" aria-live="polite" data-testid="live-status">
	{labels[status].text}
</div>
