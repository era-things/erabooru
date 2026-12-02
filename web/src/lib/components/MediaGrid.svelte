<script lang="ts">
	import { onMount, untrack } from 'svelte';
	import { useIntersectionObserver } from 'runed';
	import Masonry from './media_grid/Masonry.svelte';
	import type { MediaPreviewItem, MediaGridState } from '#lib/types/media.ts';
	import { PAGE_SIZE } from '#lib/constants.ts';
	import { fetchMediaPreviews } from '#lib/api.ts';
	import type { MediaPreviewsResponse } from '#lib/api.ts';
	import { createCursorFeed } from '#lib/utils/cursorFeed.svelte.ts';
	import { toMediaPreview } from '#lib/utils/media_utils.ts';

	let {
		query = '',
		vectorQuery = '',
		seed = '',
		pageSize = Number(PAGE_SIZE)
	}: {
		query?: string;
		vectorQuery?: string;
		seed?: string;
		pageSize?: number;
	} = $props();
	let mounted = $state(false);
	const feed = createCursorFeed<MediaPreviewItem, MediaPreviewsResponse>((data) => ({
		items: data.media.map(toMediaPreview),
		nextCursor: data.next_cursor || ''
	}));
	const media = $derived(feed.items);
	const nextCursor = $derived(feed.nextCursor || null);
	const loading = $derived(feed.loading);
	const error = $derived(feed.error?.message ?? '');

	const queryKey = $derived(JSON.stringify([query, pageSize, vectorQuery, seed]));
	let loadedKey = '';
	let loadMoreTrigger = $state<HTMLDivElement | null>(null);

	useIntersectionObserver(
		() => loadMoreTrigger,
		(entries) => {
			if (entries.some((entry) => entry.isIntersecting) && nextCursor && !loading && !error) {
				void load(true);
			}
		},
		{ rootMargin: '400px' }
	);

	export function captureState(): MediaGridState | null {
		return media.length ? { key: loadedKey, media: $state.snapshot(media), nextCursor } : null;
	}

	export function restoreState(saved: MediaGridState): boolean {
		if (saved.key !== queryKey) return false;
		loadedKey = saved.key;
		feed.restore(saved.media, saved.nextCursor ?? '');
		return true;
	}

	$effect(() => {
		if (mounted && queryKey !== loadedKey) untrack(() => void load(false));
	});

	function load(append: boolean) {
		if (vectorQuery.trim() === ':random' && !seed) return;
		loadedKey = queryKey;
		return feed.load(
			(cursor, signal) =>
				fetchMediaPreviews(query, pageSize, vectorQuery, cursor || null, signal, seed),
			{ append }
		);
	}

	onMount(() => {
		mounted = true;
	});
</script>

<Masonry items={media} />

{#if loading && !nextCursor}
	<p role="status" class="my-4 text-sm text-gray-500">Loading results...</p>
{/if}
{#if error}
	<p role="alert" class="my-4 text-sm text-red-600">Could not load results: {error}</p>
{/if}

{#if nextCursor || error}
	<div bind:this={loadMoreTrigger} class="my-4 flex justify-center">
		<button
			type="button"
			class="rounded border px-4 py-2"
			disabled={loading}
			onclick={() => load(Boolean(nextCursor))}
		>
			{loading ? 'Loading…' : error ? 'Retry' : 'Load more'}
		</button>
	</div>
{/if}
