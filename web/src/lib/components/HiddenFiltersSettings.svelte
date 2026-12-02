<script lang="ts">
	import { onMount } from 'svelte';
	import {
		fetchHiddenTagFilters,
		createHiddenTagFilter,
		selectHiddenTagFilter,
		deleteHiddenTagFilter
	} from '#lib/api.ts';
	import type { HiddenTagFilter, HiddenTagFiltersResponse } from '#lib/api.ts';
	import { createRequest } from '#lib/utils/request.svelte.ts';
	import TagAssistInput from '#lib/components/TagAssistInput.svelte';
	import ConfirmDialog from '#lib/components/ConfirmDialog.svelte';

	let confirmation: ConfirmDialog;
	const request = createRequest<HiddenTagFiltersResponse>();
	let filters = $state<HiddenTagFilter[]>([]);
	let activeFilterId = $state<number | null>(null);
	let mutating = $state(false);
	let mutationError = $state('');
	let newFilterValue = $state('');
	const busy = $derived(request.loading || mutating);
	const error = $derived(
		mutationError ||
			(request.error ? 'Could not load hidden tag filters. Try refreshing the list.' : '')
	);

	function labelFor(filter: HiddenTagFilter): string {
		return filter.value === '' ? 'Empty' : filter.value;
	}

	function loadFilters() {
		mutationError = '';
		return request.run(
			fetchHiddenTagFilters,
			(data) => {
				filters = data.filters;
				activeFilterId = data.active?.id ?? null;
			},
			{ preserveCurrent: true }
		);
	}

	async function runMutation(action: () => Promise<void>, errorPrefix: string) {
		if (busy) return;
		mutating = true;
		mutationError = '';
		try {
			await action();
		} catch (err) {
			mutationError = `${errorPrefix} ${err}`;
		} finally {
			mutating = false;
		}
	}

	function addHiddenFilter() {
		const trimmed = newFilterValue.trim();
		if (!trimmed) {
			mutationError = 'Enter a hidden tag filter.';
			return;
		}
		void runMutation(async () => {
			await createHiddenTagFilter(trimmed);
			newFilterValue = '';
			await loadFilters();
		}, 'Could not create the hidden tag filter.');
	}

	function setActiveHiddenFilter(filter: HiddenTagFilter) {
		if (activeFilterId === filter.id) return;
		void runMutation(async () => {
			await selectHiddenTagFilter(filter.id);
			activeFilterId = filter.id;
		}, 'Could not select the hidden tag filter.');
	}

	function removeHiddenFilter(filter: HiddenTagFilter) {
		if (filter.is_default) return;
		void runMutation(async () => {
			await deleteHiddenTagFilter(filter.id);
			await loadFilters();
		}, 'Could not remove the hidden tag filter.');
	}

	onMount(() => {
		void loadFilters();
	});
</script>

<ConfirmDialog bind:this={confirmation} />

<section class="space-y-4 rounded border border-gray-200 p-4">
	<div class="flex items-center justify-between">
		<h2 class="text-lg font-semibold">Hidden tag filters</h2>
		<button class="rounded border px-3 py-1 text-sm" onclick={loadFilters} disabled={busy}>
			Refresh
		</button>
	</div>
	<p class="text-sm text-gray-600">
		Create tag expressions that will be applied to every search. Use the default “Empty” filter to
		remove all restrictions.
	</p>
	<div class="flex flex-wrap gap-2">
		<TagAssistInput
			bind:value={newFilterValue}
			placeholder="e.g. human -disturbing -nudity"
			inputClass="min-w-[16rem] flex-1 rounded border px-3 py-2"
			disabled={busy}
			oncommit={addHiddenFilter}
		/>
		<button class="rounded border px-3 py-2" onclick={addHiddenFilter} disabled={busy}>
			Add filter
		</button>
	</div>
	{#if error}<p class="text-sm text-red-600" role="alert">{error}</p>{/if}
	<div class="space-y-2">
		{#if request.loading && filters.length === 0}
			<p class="text-sm text-gray-600">Loading filters…</p>
		{:else if filters.length === 0}
			<p class="text-sm text-gray-600">No custom hidden tag filters yet.</p>
		{:else}
			{#each filters as filter (filter.id)}
				<div
					class={`flex items-center justify-between gap-2 rounded border px-3 py-2 ${
						activeFilterId === filter.id ? 'border-blue-500 bg-blue-50' : 'border-gray-200'
					}`}
				>
					<button
						class={`flex-1 text-left ${busy ? 'opacity-70' : ''}`}
						onclick={() => setActiveHiddenFilter(filter)}
						disabled={busy}
					>
						<span class="font-medium">{labelFor(filter)}</span>
						{#if filter.value !== ''}
							<span class="block text-xs text-gray-600">{filter.value}</span>
						{/if}
					</button>
					<button
						class="rounded border px-2 py-1 text-sm"
						onclick={() =>
							confirmation.show(`Remove hidden tag filter "${labelFor(filter)}"?`, 'Remove', () =>
								removeHiddenFilter(filter)
							)}
						disabled={busy || filter.is_default}
					>
						Remove
					</button>
				</div>
			{/each}
		{/if}
	</div>
</section>
