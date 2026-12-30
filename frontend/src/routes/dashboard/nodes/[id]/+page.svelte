<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { api } from '$lib/api';
	import Dialog from '$lib/components/common/Dialog.svelte';
	import { formatBytes, formatUTC, formatXMR } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Node } from '$lib/types';

	let node = $state<Node | null>(null);
	let newName = $state('');
	let nameDirty = $state(false);
	let loadedId = '';
	let loading = $state(true);
	let renaming = $state(false);
	let revokeOpen = $state(false);
	let revoking = $state(false);
	let err = $state('');
	let msg = $state('');

	async function load(signal?: AbortSignal) {
		const id = page.params.id ?? '';
		const gen = sessionStore.generation;
		try {
			const res = await api.getNode(id, signal);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			node = res;
			if (!nameDirty) {
				newName = res.name;
			}
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Node not found.';
				node = null;
			}
		} finally {
			if (!signal?.aborted) {
				loading = false;
			}
		}
	}

	const reloader = createDebouncedReloader((signal) => load(signal), 250);

	onMount(() => {
		loadedId = page.params.id ?? '';
		reloader.runNow();
		const stopLive = connectLive((topic) => {
			if (topic === 'nodes' || topic === 'billing') reloader.schedule();
		});
		return () => {
			reloader.dispose();
			stopLive();
		};
	});

	$effect(() => {
		const nextId = page.params.id ?? '';
		if (loadedId && nextId !== loadedId) {
			loadedId = nextId;
			nameDirty = false;
			loading = true;
			node = null;
			err = '';
			msg = '';
			reloader.runNow();
		}
	});

	async function rename(e: Event) {
		e.preventDefault();
		if (!node || renaming) return;
		err = '';
		msg = '';
		renaming = true;
		try {
			node = await api.renameNode(node.id, newName.trim());
			newName = node.name;
			nameDirty = false;
			msg = 'Node name updated.';
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to rename node.';
		} finally {
			renaming = false;
		}
	}

	async function confirmRevoke() {
		if (!node || revoking) return;
		err = '';
		revoking = true;
		try {
			await api.revokeNode(node.id);
			revokeOpen = false;
			await goto('/dashboard/nodes');
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to revoke node.';
		} finally {
			revoking = false;
		}
	}
</script>

<p><a href="/dashboard/nodes">← Back to Nodes</a></p>

{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}

{#if loading}
	<div class="card" role="status">Loading node details…</div>
{:else if node}
	<div class="row row-between mb-3">
		<h1 class="m-0">{node.name}</h1>
		<span class="badge">{node.status}</span>
	</div>
	<p class="mut mono">Node ID: {node.id}</p>

	<div class="grid">
		<div class="card">
			<h2>Routing Rank &amp; Health</h2>
			<div class="big">{node.rank !== null ? `${node.rank} / 100` : 'Unavailable'}</div>
			<div class="mut">Rank updated: {formatUTC(node.rank_updated_at)}</div>
			<div class="mut">Last seen: {formatUTC(node.last_seen_at)}</div>
			<p class="mut mt-2">
				Rank measures historical benchmark throughput, uptime, and completion reliability only; it does not attest confidentiality or physical hardware identity.
			</p>
		</div>

		<div class="card">
			<h2>Reported Hardware</h2>
			{#if node.hardware}
				<div>Platform: <strong>{node.hardware.platform} / {node.hardware.arch}</strong></div>
				<div>Compute backend: <strong>{node.hardware.backend}</strong></div>
				<div>Reported GPU: <strong>{node.hardware.gpu_name ?? 'Unavailable'}</strong></div>
				<div>Reported Total VRAM: <strong class="num">{formatBytes(node.hardware.reported_total_vram_bytes)}</strong></div>
				<div>Reported Free VRAM: <strong class="num">{formatBytes(node.hardware.reported_free_vram_bytes)}</strong></div>
				<div>System RAM: <strong class="num">{formatBytes(node.hardware.ram_bytes)}</strong></div>
			{:else}
				<p class="mut">Reported hardware: Unavailable (node has not completed an online session yet).</p>
			{/if}
		</div>

		<div class="card">
			<h2>Tested Capacity &amp; Benchmarks</h2>
			<div>Tested verified capacity: <strong class="num">{formatBytes(node.verified_capacity_bytes)}</strong></div>
			<div>
				Tested throughput:
				<strong class="num">
					{node.measured_tokens_per_second !== null
						? `${node.measured_tokens_per_second.toFixed(1)} tok/s`
						: 'Unavailable'}
				</strong>
			</div>
			<div>
				Latency:
				<strong class="num">{node.latency_ms !== null ? `${node.latency_ms} ms` : 'Unavailable'}</strong>
			</div>
			<div>
				Uptime ratio:
				<strong class="num">
					{node.uptime_ratio !== null ? `${(node.uptime_ratio * 100).toFixed(1)}%` : 'Unavailable'}
				</strong>
			</div>
			<div>
				Success ratio:
				<strong class="num">
					{node.success_ratio !== null ? `${(node.success_ratio * 100).toFixed(1)}%` : 'Unavailable'}
				</strong>
			</div>
		</div>

		<div class="card">
			<h2>Owner Earnings &amp; Holds</h2>
			<div>Available earnings: <strong class="num">{formatXMR(node.earnings_available_piconero)}</strong></div>
			<div>Pending maturity: <strong class="num">{formatXMR(node.earnings_pending_piconero)}</strong></div>
			<div>Hold until: <strong>{formatUTC(node.hold_until, 'None')}</strong></div>
			<p class="mut mt-2">
				See <a href="/dashboard/billing/payouts">Payouts</a> for 24-hour earning maturity and fraud-hold policy.
			</p>
		</div>
	</div>

	<div class="card">
		<h2>Models on Node</h2>
		<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
		<div class="table-wrap" role="region" aria-label="Models on node table" tabindex="0">
			<table>
				<thead>
					<tr>
						<th>Model ID</th>
						<th>State</th>
						<th>Slots (active / max)</th>
						<th>Tested Capacity</th>
						<th>Updated (UTC)</th>
					</tr>
				</thead>
				<tbody>
					{#each node.models as m (m.model_id)}
						<tr>
							<td><code>{m.model_id}</code></td>
							<td><span class="badge">{m.state}</span></td>
							<td class="num">{m.active_slots} / {m.max_slots}</td>
							<td class="num">{formatBytes(m.verified_capacity_bytes)}</td>
							<td>{formatUTC(m.updated_at)}</td>
						</tr>
					{:else}
						<tr><td colspan="5" class="mut">No model state reported yet.</td></tr>
					{/each}
				</tbody>
			</table>
		</div>
	</div>

	<div class="card">
		<h2>Management</h2>
		<form class="row" onsubmit={rename}>
			<label>
				Rename node
				<input bind:value={newName} oninput={() => (nameDirty = true)} required maxlength="64" />
			</label>
			<button type="submit" disabled={renaming}>{renaming ? 'Saving…' : 'Save name'}</button>
			<button type="button" class="del" onclick={() => (revokeOpen = true)}>Revoke node</button>
		</form>
	</div>

	<Dialog open={revokeOpen} title="Revoke node access?" onClose={() => (revokeOpen = false)}>
		<p>
			Revoking <strong>{node.name}</strong> immediately terminates active WebSocket leases, interrupts running attempts
			(users are refunded), and invalidates the node credential permanently.
		</p>
		<div class="row row-end">
			<button type="button" class="sec" onclick={() => (revokeOpen = false)}>Cancel</button>
			<button type="button" class="del" disabled={revoking} onclick={confirmRevoke}>
				{revoking ? 'Revoking…' : 'Confirm revoke'}
			</button>
		</div>
	</Dialog>
{/if}
