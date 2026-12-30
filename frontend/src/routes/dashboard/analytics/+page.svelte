<script lang="ts">
	import { onMount } from 'svelte';
	import { api } from '$lib/api';
	import Dialog from '$lib/components/common/Dialog.svelte';
	import { formatUTC, formatXMR, utcRangeDays } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Analytics, Model, UsageRow } from '$lib/types';

	let analytics = $state<Analytics | null>(null);
	let usage = $state<UsageRow[]>([]);
	let usageNextCursor = $state<string | null>(null);
	let loadingMoreUsage = $state(false);
	let models = $state<Model[]>([]);
	let inspectedRequest = $state<UsageRow | null>(null);
	let modelFilter = $state('');
	let appliedModelFilter = $state<string | undefined>(undefined);
	let bucket = $state<'day' | 'hour'>('day');
	let daysBack = $state(7);
	let loading = $state(true);
	let err = $state('');

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		const { from, to } = utcRangeDays(daysBack);
		const model_id = modelFilter.trim() || undefined;
		try {
			const [a, u, m] = await Promise.all([
				api.getAnalytics({ bucket, model_id, from, to }, signal),
				api.listUsage({ model_id }, signal),
				api.listModels(signal).catch(() => null)
			]);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			analytics = a;
			usage = u.data;
			usageNextCursor = u.next_cursor;
			appliedModelFilter = model_id;
			if (m !== null) models = m.data;
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load analytics.';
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
		const model_id = appliedModelFilter;
		loadingMoreUsage = true;
		err = '';
		try {
			const u = await api.listUsage({ model_id, cursor });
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
			if (topic === 'usage' || topic === 'billing') reloader.schedule();
		});
		return () => {
			reloader.dispose();
			stopLive();
		};
	});

	async function inspectRequest(id: string) {
		err = '';
		try {
			inspectedRequest = await api.getRequestStatus(id);
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to fetch request details.';
		}
	}

	let maxReqs = $derived(Math.max(1, ...(analytics?.buckets.map((b) => b.requests) ?? [1])));
	let totalRequests = $derived((analytics?.buckets ?? []).reduce((acc, b) => acc + b.requests, 0));
	let totalSuccesses = $derived((analytics?.buckets ?? []).reduce((acc, b) => acc + b.successes, 0));
	let totalFailures = $derived((analytics?.buckets ?? []).reduce((acc, b) => acc + b.failures, 0));
</script>

<h1>Analytics &amp; Request History</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}

<div class="card">
	<form
		class="row"
		onsubmit={(e) => {
			e.preventDefault();
			reloader.runNow();
		}}
	>
		<label>
			Bucket (UTC)
			<select bind:value={bucket} onchange={() => reloader.runNow()}>
				<option value="day">Daily (UTC)</option>
				<option value="hour">Hourly (UTC)</option>
			</select>
		</label>
		<label>
			UTC Window
			<select bind:value={daysBack} onchange={() => reloader.runNow()}>
				<option value={1}>Last 24 hours</option>
				<option value={7}>Last 7 days</option>
				<option value={30}>Last 30 days</option>
			</select>
		</label>
		<label>
			Model slug filter
			<input
				bind:value={modelFilter}
				list="analytics-model-options"
				placeholder={models[0]?.id ?? 'All models'}
			/>
			<datalist id="analytics-model-options">
				{#each models as m (m.id)}
					<option value={m.id}></option>
				{/each}
			</datalist>
		</label>
		<button type="submit">Apply filters</button>
	</form>
</div>

{#if analytics}
	<div class="grid">
		<div class="card">
			<div class="mut">Requests in window</div>
			<div class="big">{totalRequests}</div>
			<div class="mut">Succeeded: {totalSuccesses} · Failed/Refunded: {totalFailures}</div>
		</div>
		<div class="card">
			<div class="mut">UTC Window</div>
			<div class="mut">{formatUTC(analytics.from)}</div>
			<div class="mut">to {formatUTC(analytics.to)}</div>
		</div>
	</div>

	<div class="card">
		<h2>Request Volume &amp; Latency Table (UTC)</h2>
		<p class="mut">Visual distribution bar chart followed by complete tabular UTC data.</p>
		{#if analytics.buckets.length > 0}
			{@const count = analytics.buckets.length}
			{@const step = 100 / count}
			{@const barW = Math.max(0.4, step * 0.8)}
			<svg
				class="bars-svg"
				viewBox="0 0 100 100"
				preserveAspectRatio="none"
				aria-hidden="true"
			>
				<line class="chart-grid-line" x1="0" y1="25" x2="100" y2="25" vector-effect="non-scaling-stroke" />
				<line class="chart-grid-line" x1="0" y1="50" x2="100" y2="50" vector-effect="non-scaling-stroke" />
				<line class="chart-grid-line" x1="0" y1="75" x2="100" y2="75" vector-effect="non-scaling-stroke" />
				<line class="chart-grid-line" x1="0" y1="99.5" x2="100" y2="99.5" vector-effect="non-scaling-stroke" />
				{#each analytics.buckets as b, i (b.start)}
					{@const h = Math.max(2, (b.requests / maxReqs) * 94)}
					<rect
						class={b.requests === maxReqs && b.requests > 0 ? 'bar-rect bar-rect-peak' : 'bar-rect'}
						x={i * step}
						y={100 - h}
						width={barW}
						height={h}
					>
						<title>{b.start}: {b.requests} req</title>
					</rect>
				{/each}
			</svg>
		{/if}
		<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
		<div class="table-wrap" role="region" aria-label="Request volume and latency table" tabindex="0">
			<table aria-label="Hourly request volume and latency in UTC">
				<thead>
					<tr>
						<th>UTC Bucket</th>
						<th>Requests</th>
						<th>Succeeded</th>
						<th>Failed</th>
						<th>Tokens (in / out)</th>
						<th>Spend</th>
						<th>p50 Latency</th>
						<th>p95 Latency</th>
					</tr>
				</thead>
				<tbody>
					{#each analytics.buckets as b (b.start)}
						<tr>
							<td>{formatUTC(b.start)}</td>
							<td class="num">{b.requests}</td>
							<td class="num">{b.successes}</td>
							<td class="num">{b.failures}</td>
							<td class="num">{b.input_tokens} / {b.output_tokens}</td>
							<td class="num">{formatXMR(b.spend_piconero)}</td>
							<td class="num">{b.p50_latency_ms !== null ? `${b.p50_latency_ms} ms` : 'Unavailable'}</td>
							<td class="num">{b.p95_latency_ms !== null ? `${b.p95_latency_ms} ms` : 'Unavailable'}</td>
						</tr>
					{:else}
						<tr><td colspan="8" class="mut">No usage buckets recorded in this UTC range.</td></tr>
					{/each}
				</tbody>
			</table>
		</div>
	</div>
{/if}

<div class="card">
	<h2>Recent Requests</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Recent requests table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>Timestamp (UTC)</th>
					<th>Model</th>
					<th>Status</th>
					<th>Tokens (in / out)</th>
					<th>Charged</th>
					<th>Latency</th>
					<th>Details</th>
				</tr>
			</thead>
			<tbody>
				{#if loading}
					<tr><td colspan="7" class="mut">Loading usage rows…</td></tr>
				{:else}
					{#each usage as u (u.request_id)}
						<tr>
							<td>{formatUTC(u.created_at)}</td>
							<td><code>{u.model_id}</code></td>
							<td><span class="badge {u.status === 'settled' ? 'ok' : ''}">{u.status}</span></td>
							<td class="num">{u.input_tokens} / {u.output_tokens}</td>
							<td class="num">
								{formatXMR(u.charged_piconero)}
								{#if u.billable === false}
									<span class="mut">(unbilled)</span>
								{/if}
							</td>
							<td class="num">{u.latency_ms !== null ? `${u.latency_ms} ms` : 'Unavailable'}</td>
							<td>
								<button type="button" class="sec" onclick={() => inspectRequest(u.request_id)}>
									Inspect
								</button>
							</td>
						</tr>
					{:else}
						<tr><td colspan="7" class="mut">No requests recorded yet.</td></tr>
					{/each}
				{/if}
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

<Dialog open={inspectedRequest !== null} title="Request Metadata" onClose={() => (inspectedRequest = null)}>
	{#if inspectedRequest}
		<p><strong>Request ID:</strong> <code class="mono">{inspectedRequest.request_id}</code></p>
		<p><strong>Model:</strong> <code>{inspectedRequest.model_id}</code></p>
		<p><strong>Status:</strong> {inspectedRequest.status}</p>
		<p><strong>Tokens:</strong> {inspectedRequest.input_tokens} in / {inspectedRequest.output_tokens} out</p>
		<p><strong>Charged:</strong> {formatXMR(inspectedRequest.charged_piconero)}</p>
		<p><strong>Verified tokenization:</strong> {String(inspectedRequest.tokenization_verified ?? true)}</p>
		{#if inspectedRequest.billing_note}
			<p><strong>Billing note:</strong> <code>{inspectedRequest.billing_note}</code></p>
		{/if}
		<p><strong>Created (UTC):</strong> {formatUTC(inspectedRequest.created_at)}</p>
		<p><strong>Finished (UTC):</strong> {formatUTC(inspectedRequest.finished_at)}</p>
	{/if}
</Dialog>
