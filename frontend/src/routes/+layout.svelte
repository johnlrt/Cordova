<script lang="ts">
	import '../app.css';
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { sessionStore } from '$lib/state/session.svelte';

	let { children } = $props();
	let theme = $state<'auto' | 'dark' | 'light'>('auto');

	onMount(() => {
		try {
			const saved = localStorage.getItem('cordova-theme');
			if (saved === 'dark' || saved === 'light') {
				theme = saved;
				document.documentElement.setAttribute('data-theme', saved);
			}
		} catch {
			// Ignore storage errors in restricted contexts
		}
		void sessionStore.refresh();
	});

	$effect(() => {
		const path = page.url.pathname;
		if (sessionStore.loaded && path.startsWith('/dashboard') && !sessionStore.session) {
			const nextTarget = `${path}${page.url.search}`;
			void goto(`/login?next=${encodeURIComponent(nextTarget)}`);
		}
	});

	function cycleTheme() {
		theme = theme === 'auto' ? 'light' : theme === 'light' ? 'dark' : 'auto';
		if (theme === 'auto') {
			document.documentElement.removeAttribute('data-theme');
			try {
				localStorage.removeItem('cordova-theme');
			} catch {
				// Ignore storage errors
			}
		} else {
			document.documentElement.setAttribute('data-theme', theme);
			try {
				localStorage.setItem('cordova-theme', theme);
			} catch {
				// Ignore storage errors
			}
		}
	}

	async function doLogout() {
		await sessionStore.logout();
		await goto('/');
	}

	function skipToMain(e: MouseEvent) {
		e.preventDefault();
		const main = document.getElementById('main-content');
		if (main) {
			main.focus();
			main.scrollIntoView({ block: 'start' });
		}
	}
</script>

<a class="skip-link" href="#main-content" tabindex="0" onclick={skipToMain}>Skip to main content</a>

<header class="topbar">
	<div class="topbar-left">
		<a href="/" class="logo">
			<svg class="logo-mark" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
				<path d="M12 3L20 7.5V16.5L12 21L4 16.5V7.5L12 3Z" />
				<path d="M12 12L20 7.5" />
				<path d="M12 12V21" />
				<path d="M12 12L4 7.5" />
			</svg>
			<span>Cordova</span>
		</a>
		<nav class="public-nav" aria-label="Primary navigation">
			{#if sessionStore.session}
				<a href="/dashboard" class={page.url.pathname.startsWith('/dashboard') ? 'on' : ''}>Dashboard</a>
				<a href="/docs" class={page.url.pathname.startsWith('/docs') ? 'on' : ''}>Documentation</a>
			{:else}
				<a href="/docs" class={page.url.pathname.startsWith('/docs') ? 'on' : ''}>Documentation</a>
				<a href="/login" class={page.url.pathname === '/login' ? 'on' : ''}>Sign in</a>
				<a href="/register" class={page.url.pathname === '/register' ? 'on' : ''}>Create account</a>
			{/if}
		</nav>
	</div>
	<div class="topbar-right">
		<button type="button" class="sec" onclick={cycleTheme} title="Switch color theme">
			Theme: {theme}
		</button>
		{#if sessionStore.session}
			<span class="mut" data-testid="session-username">{sessionStore.session.account.username}</span>
			<button type="button" class="sec" onclick={doLogout}>Sign out</button>
		{/if}
	</div>
</header>

{#if page.url.pathname.startsWith('/dashboard')}
	{@render children()}
{:else}
	<main id="main-content" tabindex="-1" class="public-main">
		{@render children()}
	</main>
{/if}
