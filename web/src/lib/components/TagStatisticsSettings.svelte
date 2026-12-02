<script lang="ts">
	import { onMount } from 'svelte';
	import { fetchTagStatisticsStatus, rebuildTagStatistics } from '#lib/api.ts';
	import type { TagStatisticsStatus } from '#lib/api.ts';
	import { createPoller } from '#lib/utils/polling.svelte.ts';
	import { createRequest } from '#lib/utils/request.svelte.ts';

	const activeStates = new Set(['available', 'pending', 'running', 'retryable', 'scheduled']);

	let status = $state<TagStatisticsStatus | null>(null);
	let legacyProfile = $state('');
	let pollError = $state('');
	const rebuildRequest = createRequest<void>();
	const active = $derived(status !== null && activeStates.has(status.state));
	const starting = $derived(rebuildRequest.loading);
	const error = $derived(
		pollError || (rebuildRequest.error ? 'Could not start the rebuild. Please try again.' : '')
	);

	const poller = createPoller<TagStatisticsStatus>({
		intervalMs: 1500,
		poll: fetchTagStatisticsStatus,
		onData: (result) => {
			status = result;
			pollError = '';
			return activeStates.has(result.state);
		},
		onError: () => {
			pollError = 'Could not check rebuild status.';
		}
	});

	onMount(() => {
		void poller.start();
	});

	function rebuild() {
		if (starting || active) return;
		pollError = '';
		const selectedLegacy = legacyProfile;
		void rebuildRequest.run(
			(signal) => rebuildTagStatistics(selectedLegacy, signal),
			() => {
				legacyProfile = '';
				void poller.start();
			}
		);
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
				Last rebuilt {new Date(status.rebuilt_at).toLocaleString()} ({status.tags}
				{status.tags === 1 ? 'tag' : 'tags'}).
			</p>
		{/if}
		{#if error}<p class="text-red-700" role="alert">{error}</p>{/if}
	</div>
</section>
