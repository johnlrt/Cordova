<script lang="ts">
	import { page } from '$app/state';
	import IncidentBanner from '$lib/components/common/IncidentBanner.svelte';
	import LiveStatus from '$lib/components/common/LiveStatus.svelte';
	import { sessionStore } from '$lib/state/session.svelte';

	let { children } = $props();

	type NavItem = { href: string; label: string; icon: string };

	const workspaceLinks: NavItem[] = [
		{ href: '/dashboard', label: 'Overview', icon: 'overview' },
		{ href: '/dashboard/nodes', label: 'Nodes', icon: 'nodes' },
		{ href: '/dashboard/keys', label: 'API Keys', icon: 'keys' },
		{ href: '/dashboard/billing', label: 'Billing', icon: 'billing' },
		{ href: '/dashboard/billing/payouts', label: 'Payouts', icon: 'payouts' },
		{ href: '/dashboard/analytics', label: 'Analytics', icon: 'analytics' }
	];

	const accountLinks: NavItem[] = [
		{ href: '/dashboard/settings/security', label: 'Security', icon: 'security' },
		{ href: '/docs', label: 'Documentation', icon: 'docs' }
	];

	function isActive(href: string): boolean {
		return (
			page.url.pathname === href ||
			(href !== '/dashboard' && page.url.pathname.startsWith(`${href}/`))
		);
	}
</script>

{#snippet navIcon(name: string)}
	<svg
		class="nav-ic"
		viewBox="0 0 24 24"
		fill="none"
		stroke="currentColor"
		stroke-width="1.5"
		stroke-linecap="round"
		stroke-linejoin="round"
		aria-hidden="true"
	>
		{#if name === 'overview'}
			<rect x="3" y="3" width="7" height="7" rx="1" />
			<rect x="14" y="3" width="7" height="7" rx="1" />
			<rect x="14" y="14" width="7" height="7" rx="1" />
			<rect x="3" y="14" width="7" height="7" rx="1" />
		{:else if name === 'nodes'}
			<rect x="3" y="4" width="18" height="6" rx="1.5" />
			<rect x="3" y="14" width="18" height="6" rx="1.5" />
			<path d="M7 7h.01M7 17h.01" />
		{:else if name === 'keys'}
			<circle cx="8" cy="15" r="4" />
			<path d="M10.85 12.15L19 4" />
			<path d="M18 5l2 2" />
			<path d="M15 8l2 2" />
		{:else if name === 'billing'}
			<rect x="3" y="5" width="18" height="14" rx="2" />
			<path d="M3 10h18" />
		{:else if name === 'payouts'}
			<path d="M7 17L17 7" />
			<path d="M8 7h9v9" />
		{:else if name === 'analytics'}
			<path d="M4 19h16" />
			<path d="M7 16v-5" />
			<path d="M12 16V7" />
			<path d="M17 16v-8" />
		{:else if name === 'security'}
			<path d="M12 3l7 3v5c0 4.5-3 8.2-7 10-4-1.8-7-5.5-7-10V6l7-3z" />
		{:else}
			<path d="M4 5.5A2.5 2.5 0 0 1 6.5 3H20v18H6.5A2.5 2.5 0 0 1 4 18.5v-13z" />
			<path d="M8 7h8M8 11h8M8 15h5" />
		{/if}
	</svg>
{/snippet}

<div class="app-shell">
	<aside class="sidebar" aria-label="Dashboard navigation">
		<div class="sidebar-section">Workspace</div>
		{#each workspaceLinks as item (item.href)}
			<a
				href={item.href}
				class={isActive(item.href) ? 'on' : ''}
				aria-current={page.url.pathname === item.href ? 'page' : undefined}
			>
				{@render navIcon(item.icon)}
				<span>{item.label}</span>
			</a>
		{/each}
		<div class="sidebar-section">Account</div>
		{#each accountLinks as item (item.href)}
			<a
				href={item.href}
				class={isActive(item.href) ? 'on' : ''}
				aria-current={page.url.pathname === item.href ? 'page' : undefined}
			>
				{@render navIcon(item.icon)}
				<span>{item.label}</span>
			</a>
		{/each}
	</aside>

	<main id="main-content" tabindex="-1" class="page-main">
		<div class="row row-between mb-3">
			<span class="mut">Account workspace · UTC metrics &amp; piconero ledger</span>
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
