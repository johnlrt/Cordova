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

	const labels: Record<LiveConnectionState, { text: string; cls: string; dot: string }> = {
		connected: { text: 'Live: connected', cls: 'ok', dot: 'ok' },
		connecting: { text: 'Live: connecting…', cls: '', dot: 'connecting' },
		reconnecting: { text: 'Live: reconnecting (polling fallback)', cls: 'warn', dot: 'warn' },
		paused: { text: 'Live: paused (tab hidden)', cls: '', dot: '' },
		offline: { text: 'Live: polling', cls: '', dot: '' }
	};
</script>

<div class="badge {labels[status].cls}" aria-live="polite" data-testid="live-status">
	<span class="live-dot {labels[status].dot}" aria-hidden="true"></span>
	<span>{labels[status].text}</span>
</div>
