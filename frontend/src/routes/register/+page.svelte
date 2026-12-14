<script lang="ts">
	import { goto } from '$app/navigation';
	import { onDestroy } from 'svelte';
	import { api } from '$lib/api';
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
	import { sessionStore } from '$lib/state/session.svelte';
	import { PRIVACY_NOTICE_VERSION } from '$lib/types';

	let username = $state('');
	let password = $state('');
	let ackPrivacy = $state(false);
	let recoveryCodes = $state<string[]>([]);
	let savedAck = $state(false);
	let copied = $state(false);
	let copyErr = $state('');
	let err = $state('');
	let busy = $state(false);

	onDestroy(() => {
		recoveryCodes = [];
		password = '';
	});

	async function submit(e: Event) {
		e.preventDefault();
		if (!ackPrivacy || busy) return;
		err = '';
		busy = true;
		try {
			const res = await api.register(username.trim(), password, PRIVACY_NOTICE_VERSION);
			sessionStore.setAuthenticated(res);
			password = '';
			recoveryCodes = res.recovery_codes;
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Account registration failed.';
		} finally {
			busy = false;
		}
	}

	async function copyCodes() {
		copyErr = '';
		try {
			await navigator.clipboard.writeText(recoveryCodes.join('\n'));
			copied = true;
		} catch {
			copyErr = 'Clipboard unavailable; copy the recovery codes manually.';
		}
	}

	async function continueToDashboard() {
		if (!savedAck) return;
		recoveryCodes = [];
		await goto('/dashboard');
	}
</script>

<h1>Create account</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}

{#if recoveryCodes.length > 0}
	<div class="card warn" role="region" aria-label="One-time recovery codes" data-testid="recovery-codes-panel">
		<div class="row" style="justify-content: space-between; align-items: center;">
			<h2 style="margin: 0;">Save your recovery codes</h2>
			<span class="badge warn">Shown once</span>
		</div>
		<p>
			These {recoveryCodes.length} single-use recovery codes are displayed once and are never stored in plaintext.
			Store them offline before proceeding.
		</p>
		<pre class="mono" data-testid="recovery-codes">{recoveryCodes.join('\n')}</pre>
		{#if copyErr}
			<p class="bad">{copyErr}</p>
		{/if}
		<div class="row" style="margin-bottom: 10px;">
			<button type="button" class="sec" onclick={copyCodes}>{copied ? 'Copied' : 'Copy recovery codes'}</button>
		</div>
		<label class="chk">
			<input type="checkbox" bind:checked={savedAck} />
			<span>I have saved these recovery codes in a secure location</span>
		</label>
		<div class="row" style="margin-top: 12px;">
			<button type="button" disabled={!savedAck} onclick={continueToDashboard}>
				Continue to dashboard
			</button>
		</div>
	</div>
{:else}
	<PrivacyNotice />

	<form class="col" onsubmit={submit}>
		<label>
			Username (3–64 characters: letters, digits, <code>.</code>, <code>_</code>, <code>-</code>)
			<input bind:value={username} minlength="3" maxlength="64" required autocomplete="username" />
		</label>
		<label>
			Password (12–128 characters)
			<input
				bind:value={password}
				type="password"
				minlength="12"
				maxlength="128"
				required
				autocomplete="new-password"
			/>
		</label>
		<label class="chk">
			<input type="checkbox" bind:checked={ackPrivacy} required />
			<span>
				I acknowledge the plaintext processing notice ({PRIVACY_NOTICE_VERSION}) and will not submit sensitive secrets.
			</span>
		</label>
		<button type="submit" disabled={busy || !ackPrivacy}>
			{busy ? 'Creating account…' : 'Create account'}
		</button>
	</form>
{/if}
