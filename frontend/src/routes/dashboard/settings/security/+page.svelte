<script lang="ts">
	import { goto } from '$app/navigation';
	import { onDestroy } from 'svelte';
	import { api } from '$lib/api';
	import { formatUTC } from '$lib/format';
	import { sessionStore } from '$lib/state/session.svelte';

	let password = $state('');
	let currentTotp = $state('');
	let setupId = $state('');
	let otpauthUri = $state('');
	let confirmCode = $state('');
	let starting = $state(false);
	let confirming = $state(false);
	let err = $state('');
	let msg = $state('');

	onDestroy(() => {
		otpauthUri = '';
		password = '';
	});

	async function startTOTP(e: Event) {
		e.preventDefault();
		if (starting) return;
		err = '';
		msg = '';
		starting = true;
		try {
			const res = await api.setupTOTP(
				password,
				sessionStore.session?.account.totp_enabled ? currentTotp.trim() : undefined
			);
			setupId = res.setup_id;
			otpauthUri = res.otpauth_uri;
			password = '';
			currentTotp = '';
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Failed to start TOTP enrollment.';
		} finally {
			starting = false;
		}
	}

	async function confirmTOTP(e: Event) {
		e.preventDefault();
		if (confirming) return;
		err = '';
		confirming = true;
		try {
			await api.confirmTOTP(setupId, confirmCode.trim());
			setupId = '';
			otpauthUri = '';
			confirmCode = '';
			msg = 'Authenticator TOTP enabled for this account.';
			await sessionStore.refresh();
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Invalid TOTP verification code.';
		} finally {
			confirming = false;
		}
	}

	async function signOutAll() {
		await sessionStore.logout();
		await goto('/');
	}
</script>

<h1>Account Security</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}
{#if msg}
	<div class="card ok-box" role="status">{msg}</div>
{/if}

{#if sessionStore.session}
	<div class="card">
		<h2>Session &amp; Authentication Status</h2>
		<p>Username: <strong>{sessionStore.session.account.username}</strong></p>
		<p>Account ID: <code class="mono">{sessionStore.session.account.id}</code></p>
		<p>
			Two-factor TOTP:
			<span class="badge {sessionStore.session.account.totp_enabled ? 'ok' : 'warn'}">
				{sessionStore.session.account.totp_enabled ? 'Enabled' : 'Disabled'}
			</span>
		</p>
		<p>Privacy notice accepted: <code>{sessionStore.session.account.privacy_notice_version}</code></p>
		<p>Session expires (UTC): {formatUTC(sessionStore.session.expires_at)}</p>
		<button type="button" class="sec" onclick={signOutAll}>Sign out now</button>
	</div>
{/if}

<div class="card">
	<h2>Authenticator App (TOTP 2FA)</h2>
	<p class="mut">TOTP verification is required before updating your Monero payout destination address.</p>
	{#if !setupId}
		<form class="col" onsubmit={startTOTP}>
			<label>
				Current password
				<input bind:value={password} type="password" required autocomplete="current-password" />
			</label>
			{#if sessionStore.session?.account.totp_enabled}
				<label>
					Current TOTP code
					<input bind:value={currentTotp} required inputmode="numeric" />
				</label>
			{/if}
			<button type="submit" disabled={starting}>
				{starting ? 'Preparing setup…' : sessionStore.session?.account.totp_enabled ? 'Rotate TOTP secret' : 'Begin TOTP setup'}
			</button>
		</form>
	{:else}
		<p>Add this provisioning URI to your authenticator app, then enter a 6-digit code to activate:</p>
		<pre class="mono">{otpauthUri}</pre>
		<form class="row" onsubmit={confirmTOTP}>
			<label>
				6-digit code
				<input bind:value={confirmCode} placeholder="123456" required inputmode="numeric" />
			</label>
			<button type="submit" disabled={confirming}>
				{confirming ? 'Verifying…' : 'Confirm TOTP'}
			</button>
		</form>
	{/if}
</div>

<div class="card">
	<h2>Data Export &amp; Account Closure (v1 Operator Workflow)</h2>
	<p class="mut">
		Prompts, token IDs, and responses are never stored persistently. Financial ledger records are kept pseudonymously
		for auditability. To request a financial/usage metadata export or permanent nonfinancial profile removal, contact
		the instance operator with your Account ID and verify ownership via TOTP or recovery code.
	</p>
</div>
