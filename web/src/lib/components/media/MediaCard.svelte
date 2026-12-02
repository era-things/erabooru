<script lang="ts">
	import type { MediaPreviewItem } from '#lib/types/media.ts';
	import { mediaBorderClass } from '#lib/utils/media_utils.ts';
	let { item }: { item: MediaPreviewItem } = $props();

	const needsCrop = $derived(item.cropped);
	const aspectRatioStyle = $derived(
		item.width > 0 && item.height > 0 ? `aspect-ratio:${item.width}/${item.height}` : undefined
	);
</script>

<a href={`/media/${item.id}`} class="group relative block">
	<div class="relative w-full overflow-hidden rounded-md" style={aspectRatioStyle}>
		<img
			src={item.url}
			alt={'media ' + item.id}
			class={'h-full w-full ' +
				(needsCrop ? 'object-cover' : '') +
				' shadow ' +
				mediaBorderClass(item.format)}
			loading="lazy"
		/>
		{#if needsCrop}
			<div
				class="pointer-events-none absolute inset-x-0 bottom-0 h-10 bg-gradient-to-b from-transparent to-black/50"
			></div>
		{/if}
	</div>
	<div
		class="absolute inset-0 rounded-md bg-black opacity-3 transition-opacity duration-200 group-hover:opacity-12"
	></div>
</a>
