<script lang="ts">
	import { page } from '$app/state';
	import IncidentBanner from '$lib/components/common/IncidentBanner.svelte';
	import LiveStatus from '$lib/components/common/LiveStatus.svelte';
	import { sessionStore } from '$lib/state/session.svelte';

	let { children } = $props();

	const navLinks: Array<[string, string]> = [
		['/dashboard', 'Overview'],
		['/dashboard/nodes', 'Nodes'],
		['/dashboard/keys', 'API Keys'],
		['/dashboard/billing', 'Billing'],
		['/dashboard/billing/payouts', 'Payouts'],
		['/dashboard/analytics', 'Analytics'],
		['/dashboard/settings/security', 'Security'],
		['/docs', 'Documentation']
	];
</script>

<div class="app-shell">
	<aside class="sidebar" aria-label="Dashboard navigation">
		{#each navLinks as [href, label] (href)}
			<a
				{href}
				class={page.url.pathname === href ||
				(href !== '/dashboard' && page.url.pathname.startsWith(`${href}/`))
					? 'on'
					: ''}
				aria-current={page.url.pathname === href ? 'page' : undefined}
			>
				{label}
			</a>
		{/each}
	</aside>

	<main id="main-content" tabindex="-1" class="page-main">
		<div class="row" style="justify-content: space-between; align-items: center; margin-bottom: 12px;">
			<span class="mut">Account workspace (UTC metrics &amp; stagenet/mainnet ledger)</span>
			<LiveStatus />
		</div>
		<IncidentBanner />
		{#if !sessionStore.loaded}
			<div class="card" role="status">Checking session…</div>
		{:else if sessionStore.session}
			{@render children()}
		{:else}
			<div class="card" role="status">Redirecting to sign in…</div>
		{/if}
	</main>
</div>
