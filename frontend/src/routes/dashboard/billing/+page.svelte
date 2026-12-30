<script lang="ts">
	import { onMount } from 'svelte';
	import { api, ApiError } from '$lib/api';
	import { generateQrMatrix, qrSvgPath } from '$lib/domain/qr';
	import { formatUTC, formatXMR } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Balance, Deposit, DepositAddress, LedgerView } from '$lib/types';

	let balance = $state<Balance | null>(null);
	let addr = $state<DepositAddress | null>(null);
	let addrUnavailable = $state('');
	let deposits = $state<Deposit[]>([]);
	let ledger = $state<LedgerView[]>([]);
	let devAmount = $state('100000000000');
	let copiedAddr = $state(false);
	let copyErr = $state('');
	let loading = $state(true);
	let depositing = $state(false);
	let err = $state('');
	let msg = $state('');
	const showDevDeposit = import.meta.env.DEV || import.meta.env.VITE_DEV_MODE === '1';

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		try {
			const [b, d, h] = await Promise.all([
				api.getBalance(signal),
				api.listDeposits(signal),
				api.listLedgerHistory(signal)
			]);
			let a: DepositAddress | null = null;
			let addrErr = '';
			try {
				a = await api.getDepositAddress(signal);
			} catch (ax: unknown) {
				if (ax instanceof ApiError && ax.code === 'wallet_unavailable') {
					addrErr = ax.message;
				} else {
					addrErr = ax instanceof Error ? ax.message : 'Deposit address unavailable.';
				}
			}
			if (signal?.aborted || gen !== sessionStore.generation) return;
			balance = b;
			addr = a;
			addrUnavailable = addrErr;
			deposits = d.data;
			ledger = h.data;
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load billing state.';
			}
		} finally {
			if (!signal?.aborted) {
				loading = false;
			}
		}
	}

	const reloader = createDebouncedReloader((signal) => load(signal), 250);

	onMount(() => {
		reloader.runNow();
		const stopLive = connectLive((topic) => {
			if (topic === 'billing') reloader.schedule();
		});
		return () => {
			reloader.dispose();
			stopLive();
		};
	});

	async function copyAddress() {
		if (!addr) return;
		copyErr = '';
		copiedAddr = false;
		try {
			await navigator.clipboard.writeText(addr.address);
			copiedAddr = true;
		} catch {
			copyErr = 'Clipboard access failed; select and copy the address manually.';
		}
	}

	async function simulateDeposit(e: Event) {
		e.preventDefault();
		if (depositing) return;
		err = '';
		msg = '';
		depositing = true;
		try {
			await api.devDeposit(devAmount.trim());
			msg = 'Dev credit deposit applied.';
			await load();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Dev deposit unavailable outside DEV_MODE.';
		} finally {
			depositing = false;
		}
	}

	let qrData = $derived.by(() => {
		if (!addr) return null;
		try {
			const mat = generateQrMatrix(addr.uri);
			return { size: mat.length, path: qrSvgPath(mat) };
		} catch {
			return null;
		}
	});
</script>

<h1>Billing &amp; Deposits</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}

<div class="grid" data-testid="balance-buckets">
	<div class="card">
		<div class="mut">Available balance</div>
		<div class="big" data-testid="balance-available">{formatXMR(balance?.available_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Reserved for active requests</div>
		<div class="big">{formatXMR(balance?.reserved_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Owner earnings (available)</div>
		<div class="big">{formatXMR(balance?.earnings_available_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Owner earnings (pending maturity)</div>
		<div class="big">{formatXMR(balance?.earnings_pending_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Reserved for payout</div>
		<div class="big">{formatXMR(balance?.payout_reserved_piconero)}</div>
	</div>
</div>

<div class="card">
	<div class="row row-between">
		<h2 class="m-0">Deposit Monero</h2>
		{#if addr}
			<span class="badge warn">{addr.network}</span>
		{/if}
	</div>
	{#if addr}
		<p>
			Credits require <strong>{addr.confirmations_required} confirmations</strong>. This deposit subaddress stays stable across requests.
		</p>
		<div class="row deposit-layout">
			{#if qrData}
				<div class="qr-box">
					<svg
						viewBox="-2 -2 {qrData.size + 4} {qrData.size + 4}"
						width="160"
						height="160"
						role="img"
						aria-label="Monero deposit URI QR code"
					>
						<rect x="-2" y="-2" width={qrData.size + 4} height={qrData.size + 4} fill="#ffffff" />
						<path d={qrData.path} fill="#000000" />
					</svg>
				</div>
			{/if}
			<div class="deposit-meta">
				<div class="mut">Deposit Subaddress</div>
				<pre class="mono">{addr.address}</pre>
				{#if copyErr}
					<p class="bad">{copyErr}</p>
				{/if}
				<div class="row">
					<button type="button" class="sec" onclick={copyAddress}>
						{copiedAddr ? 'Address copied' : 'Copy address'}
					</button>
				</div>
				<p class="mut mono mt-2">URI: <code>{addr.uri}</code></p>
			</div>
		</div>
	{:else if addrUnavailable}
		<p class="bad">{addrUnavailable}</p>
	{:else if loading}
		<p class="mut">Loading deposit subaddress…</p>
	{/if}
</div>

{#if showDevDeposit}
<div class="card">
	<h2>Test Credit Helper (DEV_MODE only)</h2>
	<form class="row" onsubmit={simulateDeposit}>
		<label>
			Amount (piconero)
			<input bind:value={devAmount} placeholder="100000000000" />
		</label>
		<button type="submit" class="sec" disabled={depositing}>
			{depositing ? 'Crediting…' : 'Credit dev deposit'}
		</button>
	</form>
</div>
{/if}

<div class="card">
	<h2>Deposits</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Deposits table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>TxID</th>
					<th>Amount</th>
					<th>Confirmations</th>
					<th>Status</th>
					<th>Observed (UTC)</th>
				</tr>
			</thead>
			<tbody>
				{#each deposits as d (d.id)}
					<tr>
						<td><code class="mono">{d.txid.slice(0, 16)}…</code></td>
						<td class="num">{formatXMR(d.amount_piconero)}</td>
						<td class="num">{d.confirmations}</td>
						<td><span class="badge">{d.status}</span></td>
						<td>{formatUTC(d.observed_at)}</td>
					</tr>
				{:else}
					<tr><td colspan="5" class="mut">No deposits recorded yet.</td></tr>
				{/each}
			</tbody>
		</table>
	</div>
</div>

<div class="card">
	<h2>Ledger History</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Ledger history table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>Kind</th>
					<th>Delta</th>
					<th>Balance After</th>
					<th>Timestamp (UTC)</th>
				</tr>
			</thead>
			<tbody>
				{#each ledger as row (row.id)}
					<tr>
						<td>{row.kind}</td>
						<td class="num">{formatXMR(row.amount_piconero)}</td>
						<td class="num">{formatXMR(row.balance_after_piconero)}</td>
						<td>{formatUTC(row.created_at)}</td>
					</tr>
				{:else}
					<tr><td colspan="4" class="mut">No ledger postings recorded yet.</td></tr>
				{/each}
			</tbody>
		</table>
	</div>
</div>
