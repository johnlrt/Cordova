<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { api } from '$lib/api';
	import { formatUTC, formatXMR } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Node } from '$lib/types';

	let nodes = $state<Node[]>([]);
	let nextCursor = $state<string | null>(null);
	let loadingMore = $state(false);
	let search = $state('');
	let statusFilter = $state('all');
	let userCode = $state('');
	let nodeName = $state('');
	let loading = $state(true);
	let linking = $state(false);
	let err = $state('');
	let msg = $state('');

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		try {
			const res = await api.listNodes({}, signal);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			nodes = res.data;
			nextCursor = res.next_cursor;
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load nodes.';
			}
		} finally {
			if (!signal?.aborted) {
				loading = false;
			}
		}
	}

	async function loadMore() {
		if (!nextCursor || loadingMore) return;
		const gen = sessionStore.generation;
		const cursor = nextCursor;
		loadingMore = true;
		err = '';
		try {
			const res = await api.listNodes({ cursor });
			if (gen !== sessionStore.generation) return;
			const seen = new Set(nodes.map((n) => n.id));
			nodes = [...nodes, ...res.data.filter((n) => !seen.has(n.id))];
			nextCursor = res.next_cursor;
		} catch (x: unknown) {
			if (gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load more nodes.';
			}
		} finally {
			loadingMore = false;
		}
	}

	const reloader = createDebouncedReloader((signal) => load(signal), 250);

	onMount(() => {
		const codeParam = page.url.searchParams.get('code');
		if (codeParam) userCode = codeParam;
		reloader.runNow();
		const stopLive = connectLive((topic) => {
			if (topic === 'nodes') reloader.schedule();
		});
		return () => {
			reloader.dispose();
			stopLive();
		};
	});

	async function link(e: Event) {
		e.preventDefault();
		if (linking) return;
		err = '';
		msg = '';
		linking = true;
		try {
			const n = await api.linkNode(userCode.trim(), nodeName.trim() || 'My Node');
			msg = `Node "${n.name}" linked successfully.`;
			userCode = '';
			nodeName = '';
			await load();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to link node.';
		} finally {
			linking = false;
		}
	}

	let filtered = $derived(
		nodes.filter((n) => {
			if (statusFilter !== 'all' && n.status !== statusFilter) return false;
			const q = search.trim().toLowerCase();
			if (q && !n.name.toLowerCase().includes(q) && !n.id.toLowerCase().includes(q)) {
				return false;
			}
			return true;
		})
	);

	function slotSummary(n: Node): string {
		if (!n.models || n.models.length === 0) return '0 / 0';
		const active = n.models.reduce((acc, m) => acc + m.active_slots, 0);
		const max = n.models.reduce((acc, m) => acc + m.max_slots, 0);
		return `${active} / ${max}`;
	}
</script>

<h1>Community Nodes</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}

<div class="card">
	<h2>Link a new node</h2>
	<p class="mut">
		Run <code>cordova-node login --server {typeof window !== 'undefined' ? window.location.origin : ''}</code> on your node host and enter the enrollment code below.
		See <a href="/docs/node-setup">Node Setup Documentation</a> for installation commands.
	</p>
	<form class="row" onsubmit={link}>
		<label>
			Enrollment code
			<input bind:value={userCode} placeholder="XXXX-XXXX" required />
		</label>
		<label>
			Node name
			<input bind:value={nodeName} placeholder="home-gpu-01" required maxlength="64" />
		</label>
		<button type="submit" disabled={linking}>{linking ? 'Linking…' : 'Link node'}</button>
	</form>
</div>

<div class="card">
	<div class="row mb-3">
		<label>
			Search by name or ID
			<input bind:value={search} placeholder="Search…" />
		</label>
		<label>
			Status filter
			<select bind:value={statusFilter}>
				<option value="all">All statuses</option>
				<option value="online">Online</option>
				<option value="busy">Busy</option>
				<option value="warming">Warming</option>
				<option value="benchmarking">Benchmarking</option>
				<option value="offline">Offline</option>
				<option value="draining">Draining</option>
				<option value="quarantined">Quarantined</option>
			</select>
		</label>
	</div>

	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Community nodes table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>Name</th>
					<th>Status</th>
					<th>Rank</th>
					<th>Slots</th>
					<th>Available Earnings</th>
					<th>Last Seen (UTC)</th>
				</tr>
			</thead>
			<tbody>
				{#if loading}
					<tr><td colspan="6" class="mut">Loading nodes…</td></tr>
				{:else}
					{#each filtered as n (n.id)}
						<tr>
							<td><a href="/dashboard/nodes/{n.id}">{n.name}</a></td>
							<td>
								<span
									class="badge {n.status === 'online' || n.status === 'busy'
										? 'ok'
										: n.status === 'quarantined'
											? 'bad'
											: n.status === 'warming' || n.status === 'benchmarking'
												? 'warn'
												: ''}"
								>
									{n.status}
								</span>
							</td>
							<td class="num">{n.rank !== null ? n.rank : 'Unavailable'}</td>
							<td class="num">{slotSummary(n)}</td>
							<td class="num">{formatXMR(n.earnings_available_piconero)}</td>
							<td>{formatUTC(n.last_seen_at)}</td>
						</tr>
					{:else}
						<tr><td colspan="6" class="mut">No matching nodes found.</td></tr>
					{/each}
				{/if}
			</tbody>
		</table>
	</div>
	{#if nextCursor}
		<div class="row pagination-row">
			<button type="button" class="sec" disabled={loadingMore} onclick={loadMore}>
				{loadingMore ? 'Loading more…' : 'Load more nodes'}
			</button>
		</div>
	{/if}
</div>
