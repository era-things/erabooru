<script lang="ts">
	import { onMount, untrack } from 'svelte';
	import Masonry from './media_grid/Masonry.svelte';
	import type { MediaPreviewItem, MediaGridState } from '$lib/types/media';
	import { PAGE_SIZE } from '$lib/constants';
	import { fetchMediaPreviews } from '$lib/api';
	import type { MediaPreviewsResponse } from '$lib/api';
	import { createRequest } from '$lib/utils/request.svelte';
	import { toMediaPreview } from '$lib/utils/media_utils';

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
	let media: MediaPreviewItem[] = $state([]);
	let mounted = $state(false);
	let nextCursor = $state<string | null>(null);
	const request = createRequest<MediaPreviewsResponse>();
	const loading = $derived(request.loading);
	const error = $derived(request.error?.message ?? '');

	const queryKey = $derived(JSON.stringify([query, pageSize, vectorQuery, seed]));
	let loadedKey = '';

	export function captureState(): MediaGridState | null {
		return media.length ? { key: loadedKey, media: $state.snapshot(media), nextCursor } : null;
	}

	export function restoreState(saved: MediaGridState): boolean {
		if (saved.key !== queryKey) return false;
		request.cancel();
		loadedKey = saved.key;
		media = saved.media;
		nextCursor = saved.nextCursor;
		return true;
	}

	$effect(() => {
		if (mounted && queryKey !== loadedKey) untrack(() => void load(null));
	});

	function load(cursor: string | null) {
		if (cursor && loading) return;
		if (vectorQuery.trim() === ':random' && !seed) return;
		loadedKey = queryKey;
		if (!cursor) {
			media = [];
			nextCursor = null;
		}
		return request.run(
			(signal) => fetchMediaPreviews(query, pageSize, vectorQuery, cursor, signal, seed),
			(data) => {
				const previews = data.media.map(toMediaPreview);
				if (cursor) {
					const loadedIds = new Set(media.map((item) => item.id));
					media = [...media, ...previews.filter((item) => !loadedIds.has(item.id))];
				} else {
					media = previews;
				}
				nextCursor = data.next_cursor || null;
			}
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
	<div class="my-4 flex justify-center">
		<button
			type="button"
			class="rounded border px-4 py-2"
			disabled={loading}
			onclick={() => load(nextCursor)}
		>
			{loading ? 'Loading…' : error ? 'Retry' : 'Load more'}
		</button>
	</div>
{/if}
