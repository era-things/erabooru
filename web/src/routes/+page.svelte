<script lang="ts">
	import MediaGrid from '$lib/components/MediaGrid.svelte';
	import TabNav from '$lib/components/TabNav.svelte';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import { createRandomSeed, parseSearchParams } from '$lib/utils/searchParams';
	import { createScrollSnapshot } from '$lib/utils/scrollSnapshot';

	let grid = $state<MediaGrid>();
	export const snapshot = createScrollSnapshot(
		() => grid?.captureState() ?? null,
		(saved) => saved !== null && (grid?.restoreState(saved) ?? false)
	);

	const search = $derived(parseSearchParams(page.url.searchParams));

	$effect(() => {
		// Canonicalize direct random-sort links too, without adding a history entry.
		if (search.vectorQuery === ':random' && !search.seed) {
			const url = new URL(page.url);
			url.searchParams.set('seed', createRandomSeed());
			void goto(url, { replaceState: true, noScroll: true, keepFocus: true });
		}
	});
</script>

<div class="h-screen">
	<TabNav active="media" />
	<MediaGrid bind:this={grid} {...search} />
</div>
