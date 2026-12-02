<script lang="ts">
	import MediaCard from '../media/MediaCard.svelte';
	import { distributeByHeight } from '#lib/masonryDistribution.ts';
	import type { MediaPreviewItem } from '#lib/types/media.ts';
	import { innerWidth } from 'svelte/reactivity/window';

	let { items }: { items: MediaPreviewItem[] } = $props();
	const columnCount = $derived(Math.max(Math.floor((innerWidth.current ?? 0) / 300), 2));
	const columns = $derived(distributeByHeight(items, columnCount));
</script>

<div
	class="grid items-start gap-3"
	style:grid-template-columns={`repeat(${columnCount}, minmax(0, 1fr))`}
>
	{#each columns as column, index (index)}
		<div class="flex flex-col gap-3">
			{#each column as item (item.id)}
				<MediaCard {item} />
			{/each}
		</div>
	{/each}
</div>
