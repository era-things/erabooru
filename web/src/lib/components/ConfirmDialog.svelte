<script lang="ts">
	import { tick } from 'svelte';

	const titleId = $props.id();
	let dialog: HTMLDialogElement;
	let prompt = $state('');
	let label = $state('');
	let confirmAction: () => void;

	export async function show(message: string, buttonLabel: string, action: () => void) {
		prompt = message;
		label = buttonLabel;
		confirmAction = action;
		await tick();
		if (dialog?.isConnected && !dialog.open) dialog.showModal();
	}

	function confirm() {
		dialog.close();
		confirmAction();
	}
</script>

<dialog
	bind:this={dialog}
	aria-labelledby={titleId}
	class="m-auto w-[calc(100%-2rem)] max-w-sm rounded-lg border border-gray-200 bg-white p-5 text-gray-900 shadow-xl backdrop:bg-black/40"
>
	<h2 id={titleId} class="font-semibold">{prompt}</h2>
	<div class="mt-5 flex justify-end gap-2">
		<button type="button" class="rounded border px-3 py-1.5" onclick={() => dialog.close()}>
			Cancel
		</button>
		<button type="button" class="rounded bg-blue-600 px-3 py-1.5 text-white" onclick={confirm}>
			{label}
		</button>
	</div>
</dialog>
