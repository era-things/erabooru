<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { fetchTagStatisticsStatus, rebuildTagStatistics } from '#lib/api.ts';
	import type { TagStatisticsStatus } from '#lib/api.ts';
	import { createPoller } from '#lib/utils/polling.svelte.ts';

	const activeStates = new Set(['available', 'pending', 'running', 'retryable', 'scheduled']);

	let status = $state<TagStatisticsStatus | null>(null);
	let starting = $state(false);
	let legacyProfile = $state('');
	let error = $state('');
	const active = $derived(status !== null && activeStates.has(status.state));
	let destroyed = false;
	let rebuildController: AbortController | undefined;

	onDestroy(() => {
		destroyed = true;
		rebuildController?.abort();
	});

	const poller = createPoller<TagStatisticsStatus>({
		intervalMs: 1500,
		poll: fetchTagStatisticsStatus,
		onData: (result) => {
			status = result;
			error = '';
			return activeStates.has(result.state);
		},
		onError: () => {
			error = 'Could not check rebuild status.';
		}
	});

	onMount(() => {
		void poller.start();
	});

	async function rebuild() {
		if (starting || active || destroyed) return;
		starting = true;
		error = '';
		const controller = new AbortController();
		rebuildController = controller;
		try {
			await rebuildTagStatistics(legacyProfile, controller.signal);
			if (destroyed || controller.signal.aborted) return;
			legacyProfile = '';
			void poller.start();
		} catch {
			if (!destroyed && !controller.signal.aborted) {
				error = 'Could not start the rebuild. Please try again.';
			}
		} finally {
			if (rebuildController === controller) rebuildController = undefined;
			if (!destroyed) starting = false;
		}
	}
</script>

<section class="space-y-3 rounded border border-gray-200 p-4">
	<h2 class="text-lg font-semibold">Tag recommendations</h2>
	<p class="text-sm text-gray-600">
		Tag recommendations update automatically as you edit your collection. Rebuild to train the
		classifiers again using your current tags and feedback.
	</p>
	{#if status && status.legacy_embeddings > 0 && status.active_profile}
		<label class="block text-sm">
			<input
				type="checkbox"
				checked={legacyProfile === status.active_profile}
				disabled={active || starting}
				onchange={(event) => {
					legacyProfile = event.currentTarget.checked ? (status?.active_profile ?? '') : '';
				}}
			/>
			Include {status.legacy_embeddings} older embeddings in training. I confirm they were all created
			with the current model and preprocessing.
		</label>
	{/if}
	<button
		class="rounded border px-3 py-1 disabled:opacity-50"
		disabled={starting || active || !status}
		onclick={rebuild}
	>
		{starting || active ? 'Rebuilding tag recommendations...' : 'Rebuild tag recommendations'}
	</button>
	<div aria-live="polite" class="space-y-1 text-sm text-gray-600">
		{#if active}
			<progress aria-label="Rebuilding tag recommendations" class="block w-60"></progress>
			<p>
				{status?.state === 'running'
					? 'Training tag classifiers. Current recommendations remain available.'
					: status?.state === 'retryable'
						? 'Rebuild interrupted. Waiting to retry...'
						: 'Rebuild queued...'}
			</p>
		{:else if status?.state === 'discarded' || status?.state === 'cancelled'}
			<p class="text-red-700">Rebuild did not complete. You can try again.</p>
		{:else if status?.rebuilt_at}
			<p>
				{status.tags} tags available. Last rebuilt {new Date(status.rebuilt_at).toLocaleString()}.
			</p>
		{/if}
	</div>
	{#if error}<p role="alert" class="text-sm text-red-700">{error}</p>
		<button class="text-sm underline" onclick={() => void poller.start()}>
			Refresh status
		</button>{/if}
</section>
