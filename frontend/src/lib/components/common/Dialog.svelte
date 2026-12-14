<script lang="ts">
	import type { Snippet } from 'svelte';

	let {
		open,
		title,
		onClose,
		children
	}: {
		open: boolean;
		title: string;
		onClose: () => void;
		children: Snippet;
	} = $props();

	let dialogEl: HTMLDialogElement | null = null;
	let previousFocus: HTMLElement | null = null;
	const uid = $props.id();
	const titleId = `cordova-modal-title-${uid}`;

	$effect(() => {
		if (!dialogEl) return;
		if (open && !dialogEl.open) {
			previousFocus =
				document.activeElement instanceof HTMLElement ? document.activeElement : null;
			dialogEl.showModal();
		} else if (!open && dialogEl.open) {
			dialogEl.close();
			previousFocus?.focus();
			previousFocus = null;
		}
	});
</script>

<dialog
	bind:this={dialogEl}
	class="modal"
	aria-labelledby={titleId}
	oncancel={(e) => {
		e.preventDefault();
		onClose();
	}}
>
	<div class="row" style="justify-content: space-between; align-items: center; margin-bottom: 12px;">
		<h2 id={titleId} style="margin: 0;">{title}</h2>
		<button type="button" class="sec" onclick={onClose} aria-label="Close dialog">Close</button>
	</div>
	{@render children()}
</dialog>
