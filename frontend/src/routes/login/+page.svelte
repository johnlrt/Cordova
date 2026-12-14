<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { api, validateSafeNextPath } from '$lib/api';
	import { sessionStore } from '$lib/state/session.svelte';

	let username = $state('');
	let password = $state('');
	let totpCode = $state('');
	let err = $state('');
	let busy = $state(false);

	async function submit(e: Event) {
		e.preventDefault();
		err = '';
		busy = true;
		try {
			const res = await api.login(username.trim(), password, totpCode.trim() || undefined);
			sessionStore.setAuthenticated(res);
			password = '';
			totpCode = '';
			const next = validateSafeNextPath(page.url.searchParams.get('next'));
			await goto(next);
		} catch (x: unknown) {
			err = x instanceof Error ? x.message : 'Sign-in failed.';
		} finally {
			busy = false;
		}
	}
</script>

<h1>Sign in</h1>
{#if err}
	<div class="card err-box" role="alert">{err}</div>
{/if}

<form class="col" onsubmit={submit}>
	<label>
		Username
		<input bind:value={username} required autocomplete="username" />
	</label>
	<label>
		Password
		<input bind:value={password} type="password" required autocomplete="current-password" />
	</label>
	<label>
		Authenticator code (if TOTP is enabled)
		<input
			bind:value={totpCode}
			inputmode="numeric"
			autocomplete="one-time-code"
			placeholder="6 digits"
		/>
	</label>
	<button type="submit" disabled={busy}>{busy ? 'Signing in…' : 'Sign in'}</button>
</form>

<p class="mut" style="margin-top: 14px;">
	Forgot your password or lost TOTP access? <a href="/recover">Recover with a one-time recovery code</a>
</p>
<p class="mut">
	New to Cordova? <a href="/register">Create an account</a>
</p>
