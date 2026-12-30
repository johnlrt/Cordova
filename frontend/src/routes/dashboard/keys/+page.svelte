<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { api } from '$lib/api';
	import Dialog from '$lib/components/common/Dialog.svelte';
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
	import SecretReveal from '$lib/components/common/SecretReveal.svelte';
	import { formatUTC, formatXMR, parseXMRToPiconero } from '$lib/format';
	import { sessionStore } from '$lib/state/session.svelte';
	import type { ApiKey, Model } from '$lib/types';

	let keys = $state<ApiKey[]>([]);
	let models = $state<Model[]>([]);
	let name = $state('');
	let capXMR = $state('0.1');
	let selectedPerms = $state<Record<string, boolean>>({
		'chat:write': true,
		'models:read': true,
		'usage:read': true
	});
	let selectedModels = $state<Record<string, boolean>>({});
	let ackPlaintext = $state(false);
	let revealedSecret = $state('');
	let revokeTarget = $state<ApiKey | null>(null);
	let loading = $state(true);
	let creating = $state(false);
	let revoking = $state(false);
	let err = $state('');
	let msg = $state('');

	onDestroy(() => {
		revealedSecret = '';
	});

	async function load(signal?: AbortSignal) {
		const gen = sessionStore.generation;
		try {
			const [keyRes, modelRes] = await Promise.all([
				api.listKeys(signal),
				api.listModels(signal).catch(() => null)
			]);
			if (signal?.aborted || gen !== sessionStore.generation) return;
			keys = keyRes.data;
			if (modelRes !== null) {
				models = modelRes.data;
				const nextSelected: Record<string, boolean> = {};
				for (const m of models) {
					nextSelected[m.id] = m.id in selectedModels ? selectedModels[m.id] : true;
				}
				selectedModels = nextSelected;
			}
			err = '';
		} catch (x: unknown) {
			if (!signal?.aborted && gen === sessionStore.generation) {
				err = x instanceof Error ? x.message : 'Failed to load API keys.';
			}
		} finally {
			if (!signal?.aborted) {
				loading = false;
			}
		}
	}

	onMount(() => {
		const ctrl = new AbortController();
		void load(ctrl.signal);
		return () => ctrl.abort();
	});

	async function create(e: Event) {
		e.preventDefault();
		if (creating) return;
		err = '';
		msg = '';
		revealedSecret = '';

		const permissions = Object.entries(selectedPerms)
			.filter(([, v]) => v)
			.map(([k]) => k as 'chat:write' | 'models:read' | 'usage:read');
		if (permissions.length === 0) {
			err = 'Select at least one permission scope.';
			return;
		}
		const modelIds = Object.entries(selectedModels)
			.filter(([, v]) => v)
			.map(([k]) => k);
		if (modelIds.length === 0) {
			err = 'Select at least one allowed model.';
			return;
		}
		const capPico = parseXMRToPiconero(capXMR);
		if (!capPico) {
			err = 'Invalid daily spend cap in XMR (up to 12 decimal places, > 0).';
			return;
		}
		if (!ackPlaintext) {
			err = 'Confirm the plaintext privacy disclosure before creating an API key.';
			return;
		}

		creating = true;
		try {
			const res = await api.createKey({
				name: name.trim(),
				permissions,
				model_ids: modelIds,
				daily_spend_cap_piconero: capPico
			});
			revealedSecret = res.secret;
			name = '';
			msg = `API key "${res.key.name}" created.`;
			await load();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to create API key.';
		} finally {
			creating = false;
		}
	}

	async function confirmRevoke() {
		if (!revokeTarget || revoking) return;
		err = '';
		revoking = true;
		try {
			await api.deleteKey(revokeTarget.id);
			msg = `API key "${revokeTarget.name}" revoked.`;
			revokeTarget = null;
			await load();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to revoke API key.';
		} finally {
			revoking = false;
		}
	}

	let availableModelIds = $derived(models.map((m) => m.id));
</script>

<h1>API Keys</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}

{#if revealedSecret}
	<SecretReveal
		title="New API Key Secret"
		secret={revealedSecret}
		onDismiss={() => (revealedSecret = '')}
	/>
{/if}

<PrivacyNotice compact />

<div class="card">
	<h2>Create API key</h2>
	<form class="col" onsubmit={create}>
		<label>
			Key name
			<input bind:value={name} placeholder="cli-automation" required maxlength="64" />
		</label>
		<label>
			Daily spend cap (XMR, UTC day)
			<input bind:value={capXMR} required placeholder="0.1" inputmode="decimal" />
		</label>

		<fieldset>
			<legend>Permissions</legend>
			{#each ['chat:write', 'models:read', 'usage:read'] as scope (scope)}
				<label class="chk">
					<input type="checkbox" bind:checked={selectedPerms[scope]} />
					<code>{scope}</code>
				</label>
			{/each}
		</fieldset>

		<fieldset>
			<legend>Allowed models</legend>
			{#if loading && availableModelIds.length === 0}
				<p class="mut m-0">Loading models…</p>
			{:else if availableModelIds.length === 0}
				<p class="mut m-0">No models available from the gateway.</p>
			{:else}
				{#each availableModelIds as mid (mid)}
					<label class="chk">
						<input type="checkbox" bind:checked={selectedModels[mid]} />
						<code>{mid}</code>
					</label>
				{/each}
			{/if}
		</fieldset>

		<label class="chk">
			<input type="checkbox" bind:checked={ackPlaintext} required />
			<span>I understand prompts sent with this key reach community nodes in plaintext.</span>
		</label>

		<button type="submit" disabled={creating || !ackPlaintext || availableModelIds.length === 0}>
			{creating ? 'Creating…' : 'Create key'}
		</button>
	</form>
</div>

<div class="card">
	<h2>Active Keys</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Active API keys table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>Name</th>
					<th>Prefix</th>
					<th>Scopes</th>
					<th>Models</th>
					<th>Daily Spend Cap</th>
					<th>Last Used (UTC)</th>
					<th>Actions</th>
				</tr>
			</thead>
			<tbody>
				{#if loading}
					<tr><td colspan="7" class="mut">Loading keys…</td></tr>
				{:else}
					{#each keys as k (k.id)}
						<tr>
							<td>{k.name}</td>
							<td><code>{k.prefix}…</code></td>
							<td>{k.permissions.join(', ')}</td>
							<td>{k.model_ids.join(', ')}</td>
							<td class="num">{formatXMR(k.daily_spend_cap_piconero)}</td>
							<td>{k.last_used_at ? formatUTC(k.last_used_at) : 'Never used.'}</td>
							<td>
								<button
									type="button"
									class="del"
									onclick={(e) => {
										e.currentTarget.focus();
										revokeTarget = k;
									}}
								>
									Revoke
								</button>
							</td>
						</tr>
					{:else}
						<tr><td colspan="7" class="mut">No active API keys yet.</td></tr>
					{/each}
				{/if}
			</tbody>
		</table>
	</div>
</div>

<Dialog open={revokeTarget !== null} title="Revoke API key?" onClose={() => (revokeTarget = null)}>
	{#if revokeTarget}
		<p>
			Revoking <strong>{revokeTarget.name}</strong> (<code>{revokeTarget.prefix}…</code>) cancels any active
			inference requests using this key and permanently rejects future requests.
		</p>
		<div class="row row-end">
			<button type="button" class="sec" onclick={() => (revokeTarget = null)}>Cancel</button>
			<button type="button" class="del" disabled={revoking} onclick={confirmRevoke}>
				{revoking ? 'Revoking…' : 'Confirm revoke'}
			</button>
		</div>
	{/if}
</Dialog>
