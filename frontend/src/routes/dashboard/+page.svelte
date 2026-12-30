<script lang="ts">
	import { onMount } from 'svelte';
	import { api } from '$lib/api';
	import { formatUTC, formatXMR } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Balance, Node, UsageRow } from '$lib/types';

	let balance = $state<Balance | null>(null);
	let nodes = $state<Node[]>([]);
	let usage = $state<UsageRow[]>([]);
	let usageNextCursor = $state<string | null>(null);
	let loadingMoreUsage = $state(false);
	let loading = $state(true);
	let err = $state('');

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		try {
			const [b, n, u] = await Promise.all([
				api.getBalance(signal),
				api.listNodes({}, signal),
				api.listUsage({}, signal)
			]);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			balance = b;
			nodes = n.data;
			usage = u.data;
			usageNextCursor = u.next_cursor;
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load dashboard summary.';
			}
		} finally {
			if (!signal?.aborted) {
				loading = false;
			}
		}
	}

	async function loadMoreUsage() {
		if (!usageNextCursor || loadingMoreUsage) return;
		const gen = sessionStore.generation;
		const cursor = usageNextCursor;
		loadingMoreUsage = true;
		err = '';
		try {
			const u = await api.listUsage({ cursor });
			if (gen !== sessionStore.generation) return;
			const seen = new Set(usage.map((row) => row.request_id));
			usage = [...usage, ...u.data.filter((row) => !seen.has(row.request_id))];
			usageNextCursor = u.next_cursor;
		} catch (x: unknown) {
			if (gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load more requests.';
			}
		} finally {
			loadingMoreUsage = false;
		}
	}

	const reloader = createDebouncedReloader((signal) => load(signal), 250);

	onMount(() => {
		reloader.runNow();
		const stopLive = connectLive((topic) => {
			if (topic === 'billing' || topic === 'nodes' || topic === 'usage') {
				reloader.schedule();
			}
		});
		return () => {
			reloader.dispose();
			stopLive();
		};
	});

	let onlineCount = $derived(nodes.filter((n) => n.status === 'online' || n.status === 'busy').length);
</script>

<h1>Account Overview</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}

<div class="grid" data-testid="overview-cards">
	<div class="card">
		<div class="mut">Available spend balance</div>
		<div class="big" data-testid="overview-available">{formatXMR(balance?.available_piconero)}</div>
		<div class="mut">Reserved: <span class="num">{formatXMR(balance?.reserved_piconero)}</span></div>
		<p class="mt-2"><a href="/dashboard/billing">Manage billing &amp; deposits</a></p>
	</div>
	<div class="card">
		<div class="mut">Owner earnings (available)</div>
		<div class="big">{formatXMR(balance?.earnings_available_piconero)}</div>
		<div class="mut">Pending maturity: <span class="num">{formatXMR(balance?.earnings_pending_piconero)}</span></div>
		<p class="mt-2"><a href="/dashboard/billing/payouts">Payout settings</a></p>
	</div>
	<div class="card">
		<div class="mut">My community nodes</div>
		<div class="big">{loading ? 'Loading…' : `${onlineCount} / ${nodes.length} online`}</div>
		<p class="mt-2"><a href="/dashboard/nodes">Manage nodes</a></p>
	</div>
	<div class="card">
		<div class="mut">Recorded requests</div>
		<div class="big" data-testid="overview-requests">
			{loading ? 'Loading…' : usageNextCursor ? `${usage.length}+` : usage.length}
		</div>
		<p class="mt-2"><a href="/dashboard/analytics">View analytics</a></p>
	</div>
</div>

{#if balance && balance.available_piconero === '0' && nodes.length === 0}
	<div class="card">
		<strong>Next step:</strong> <a href="/dashboard/billing">fund your balance</a> and
		<a href="/dashboard/keys">create an API key</a>, or <a href="/dashboard/nodes">link a node</a> to earn owner share.
	</div>
{/if}

{#if usage.length > 0}
	<div class="card">
		<h2>Recent requests (UTC)</h2>
		<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
		<div class="table-wrap" role="region" aria-label="Recent requests table" tabindex="0">
			<table>
				<thead>
					<tr>
						<th>Time</th>
						<th>Model</th>
						<th>Status</th>
						<th>Tokens (in / out)</th>
						<th>Charged</th>
					</tr>
				</thead>
				<tbody>
					{#each usage as row (row.request_id)}
						<tr>
							<td>{formatUTC(row.created_at)}</td>
							<td><code>{row.model_id}</code></td>
							<td>{row.status}</td>
							<td class="num">{row.input_tokens} / {row.output_tokens}</td>
							<td class="num">{formatXMR(row.charged_piconero)}</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
		{#if usageNextCursor}
			<div class="row pagination-row">
				<button type="button" class="sec" disabled={loadingMoreUsage} onclick={loadMoreUsage}>
					{loadingMoreUsage ? 'Loading more…' : 'Load more requests'}
				</button>
			</div>
		{/if}
	</div>
{/if}
