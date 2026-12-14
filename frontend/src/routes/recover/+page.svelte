<script lang="ts">
	import { goto } from '$app/navigation';
	import { api } from '$lib/api';
	import { sessionStore } from '$lib/state/session.svelte';

	let username = $state('');
	let recoveryCode = $state('');
	let newPassword = $state('');
	let err = $state('');
	let busy = $state(false);

	async function submit(e: Event) {
		e.preventDefault();
		err = '';
		busy = true;
		try {
			const res = await api.recover(username.trim(), recoveryCode.trim(), newPassword);
			recoveryCode = '';
			newPassword = '';
			sessionStore.setAuthenticated(res);
			await goto('/dashboard');
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Account recovery failed.';
		} finally {
			busy = false;
		}
	}
</script>

<h1>Account recovery</h1>
<div class="card warn" role="note">
	<strong>Security Cooldown Policy:</strong>
	Using a recovery code revokes all active browser sessions, disables TOTP (you must re-enroll 2FA), and holds owner
	payouts for 24 hours.
</div>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}

<form class="col" onsubmit={submit}>
	<label>
		Username
		<input bind:value={username} required autocomplete="username" />
	</label>
	<label>
		One-time recovery code
		<input bind:value={recoveryCode} required placeholder="crv_…" autocomplete="off" />
	</label>
	<label>
		New password (12–128 characters)
		<input
			bind:value={newPassword}
			type="password"
			minlength="12"
			maxlength="128"
			required
			autocomplete="new-password"
		/>
	</label>
	<button type="submit" disabled={busy}>{busy ? 'Resetting access…' : 'Recover account'}</button>
</form>
