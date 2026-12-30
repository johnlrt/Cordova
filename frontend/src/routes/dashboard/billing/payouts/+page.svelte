<script lang="ts">
	import { onMount } from 'svelte';
	import { api } from '$lib/api';
	import { formatUTC, formatXMR } from '$lib/format';
	import { connectLive } from '$lib/live';
	import { createDebouncedReloader } from '$lib/live/debounce';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { Balance, Payout, PayoutSettings } from '$lib/types';

	let balance = $state<Balance | null>(null);
	let settings = $state<PayoutSettings | null>(null);
	let payouts = $state<Payout[]>([]);
	let address = $state('');
	let addressDirty = $state(false);
	let password = $state('');
	let totpCode = $state('');
	let loading = $state(true);
	let saving = $state(false);
	let err = $state('');
	let msg = $state('');

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		try {
			const [b, s, p] = await Promise.all([
				api.getBalance(signal),
				api.getPayoutSettings(signal),
				api.listPayouts(signal)
			]);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			balance = b;
			settings = s;
			if (!addressDirty) {
				address = s.address || '';
			}
			payouts = p.data;
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load payouts.';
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

	async function saveAddress(e: Event) {
		e.preventDefault();
		if (saving) return;
		err = '';
		msg = '';
		saving = true;
		try {
			const step = await api.stepUp(password, totpCode.trim());
			settings = await api.updatePayoutSettings(address.trim(), step.step_up_token);
			password = '';
			totpCode = '';
			msg = 'Payout destination updated. A 24-hour security cooldown now applies.';
			addressDirty = false;
			await load();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to save payout address.';
		} finally {
			saving = false;
		}
	}

	function payoutStatusLabel(status: Payout['status']): string {
		return status === 'unknown' ? 'Under reconciliation' : status;
	}
</script>

<h1>Owner Payouts</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}
{#if loading}
	<div class="card mut" role="status">Loading payout balances, settings, and history…</div>
{/if}

<div class="grid">
	<div class="card">
		<div class="mut">Available for payout</div>
		<div class="big">{formatXMR(balance?.earnings_available_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Pending maturity (24h+)</div>
		<div class="big">{formatXMR(balance?.earnings_pending_piconero)}</div>
	</div>
	<div class="card">
		<div class="mut">Reserved in active payout</div>
		<div class="big">{formatXMR(balance?.payout_reserved_piconero)}</div>
	</div>
</div>

<div class="card">
	<div class="row row-between">
		<h2 class="m-0">Payout Destination</h2>
		<span class="badge warn">{settings?.network ?? 'stagenet'}</span>
	</div>
	<p class="mut">
		Automatic payout batches run every 6 hours UTC once mature earnings reach at least
		<strong class="num">{formatXMR(settings?.minimum_piconero)}</strong>.
		Changing the payout destination enforces a 24-hour security cooldown and requires active TOTP 2FA.
	</p>
	{#if settings?.eligible_after}
		<p class="badge warn">Payout cooldown until: {formatUTC(settings.eligible_after)}</p>
	{/if}
	<form class="col" onsubmit={saveAddress}>
		<label>
			Monero payout address ({settings?.network ?? 'stagenet'})
			<input bind:value={address} oninput={() => (addressDirty = true)} required placeholder="95 or 106 Base58 characters" />
		</label>
		<label>
			Account password (step-up confirmation)
			<input bind:value={password} type="password" required autocomplete="current-password" />
		</label>
		<label>
			Authenticator TOTP code
			<input bind:value={totpCode} required inputmode="numeric" placeholder="6 digits" />
		</label>
		<button type="submit" disabled={saving}>{saving ? 'Saving…' : 'Save payout address'}</button>
	</form>
</div>

<div class="card">
	<h2>Payout History</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Payout history table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>Payout ID</th>
					<th>Amount</th>
					<th>Status</th>
					<th>TxIDs</th>
					<th>Hold Reason</th>
					<th>Updated (UTC)</th>
				</tr>
			</thead>
			<tbody>
				{#if loading}
					<tr><td colspan="6" class="mut">Loading payouts…</td></tr>
				{:else}
					{#each payouts as p (p.id)}
						<tr>
							<td><code class="mono">{p.id.slice(0, 12)}…</code></td>
							<td class="num">{formatXMR(p.amount_piconero)}</td>
							<td>
								<span class="badge {p.status === 'unknown' ? 'warn' : p.status === 'confirmed' ? 'ok' : ''}">
									{payoutStatusLabel(p.status)}
								</span>
							</td>
							<td class="mono">{p.txids.length > 0 ? p.txids.map((t) => `${t.slice(0, 12)}…`).join(', ') : 'None'}</td>
							<td>{p.hold_reason ?? 'None'}</td>
							<td>{formatUTC(p.updated_at)}</td>
						</tr>
					{:else}
						<tr><td colspan="6" class="mut">No payouts recorded yet.</td></tr>
					{/each}
				{/if}
			</tbody>
		</table>
	</div>
</div>
