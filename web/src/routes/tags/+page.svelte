<script lang="ts">
	import { onMount, untrack } from 'svelte';
	import { SvelteSet } from 'svelte/reactivity';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import TabNav from '#lib/components/TabNav.svelte';
	import { fetchTags, fetchTagReview, MEDIA_BATCH_SIZE, sendTagFeedbackBatch } from '#lib/api.ts';
	import type { TagFeedbackAction } from '#lib/api.ts';
	import type { TagCount, MediaItem } from '#lib/types/media.ts';
	import type { TagReviewResponse } from '#lib/api.ts';
	import { createCursorFeed } from '#lib/utils/cursorFeed.svelte.ts';
	import { mediaBorderClass } from '#lib/utils/media_utils.ts';
	import { createScrollSnapshot } from '#lib/utils/scrollSnapshot.ts';

	const disabledTags = new Set(['tagme']);

	let tags: TagCount[] = $state([]);
	let tagFilter = $state('');
	const visibleTags = $derived.by(() => {
		const filter = tagFilter.trim().toLowerCase();
		return filter ? tags.filter((tag) => tag.name.toLowerCase().includes(filter)) : tags;
	});
	let active = $state('');
	let representatives: MediaItem[] = $state([]);
	const selected = new SvelteSet<string>();
	const feed = createCursorFeed<MediaItem, TagReviewResponse>((data) => ({
		items: data.media,
		nextCursor: data.next_cursor
	}));
	const media = $derived(feed.items);
	const nextCursor = $derived(feed.nextCursor);
	const loading = $derived(feed.loading);
	let saving = $state(false);
	let feedbackError = $state('');
	const error = $derived(feedbackError || (feed.error ? 'Could not load media. Try again.' : ''));
	let tagsError = $state('');
	let notice = $state('');

	export const snapshot = createScrollSnapshot(
		() => ({
			...$state.snapshot({
				tags,
				active,
				representatives,
				media,
				nextCursor,
				notice,
				feedbackError
			}),
			selected: [...selected]
		}),
		(saved) => {
			if (saving) return false;
			const tag = page.url.searchParams.get('tag') ?? '';
			if (saved.active !== (disabledTags.has(tag) ? '' : tag)) return false;
			({ tags, active, representatives, notice, feedbackError } = saved);
			selected.clear();
			for (const id of saved.selected) selected.add(id);
			feed.restore(saved.media, saved.nextCursor);
			return true;
		}
	);

	onMount(() => {
		const controller = new AbortController();
		void fetchTags(controller.signal)
			.then((loaded) => {
				if (!controller.signal.aborted) tags = loaded;
			})
			.catch(() => {
				if (!controller.signal.aborted) {
					tagsError = 'Could not load tags. Reload the page to try again.';
				}
			});
		return () => controller.abort();
	});
	$effect(() => {
		const tag = page.url.searchParams.get('tag') ?? '';
		// Finish saving feedback for the old view before restoring history.
		if (saving) return;
		untrack(() => {
			const next = disabledTags.has(tag) ? '' : tag;
			if (next !== active) load(next);
		});
	});

	function selectTag(tag: string) {
		if (saving || disabledTags.has(tag)) return;
		if (tag === active) return load(tag);
		const url = new URL(page.url.href);
		url.searchParams.set('tag', tag);
		return goto(url, { reset: false });
	}

	function load(tag: string, more = false) {
		if (saving || (more && loading)) return;
		active = tag;
		feedbackError = '';
		if (!more) {
			representatives = [];
			selected.clear();
			notice = '';
		}
		if (!tag) {
			feed.reset();
			return;
		}
		return feed.load((cursor, signal) => fetchTagReview(tag, cursor, signal), {
			append: more,
			onSuccess: (data, append) => {
				if (!append) representatives = data.representatives;
			}
		});
	}

	function toggle(id: string) {
		if (selected.has(id)) selected.delete(id);
		else selected.add(id);
	}

	async function apply(action: Exclude<TagFeedbackAction, 'clear'>) {
		if (saving || loading || !selected.size) return;
		saving = true;
		feedbackError = '';
		feed.clearError();
		notice = '';
		const ids = [...selected];
		const tagName = active;
		const succeeded = new SvelteSet<string>();
		const missing = new SvelteSet<string>();
		let countChange = 0;
		try {
			for (let i = 0; i < ids.length; i += MEDIA_BATCH_SIZE) {
				const results = await sendTagFeedbackBatch(
					ids.slice(i, i + MEDIA_BATCH_SIZE),
					tagName,
					action
				);
				for (const result of results) {
					if (result.found) {
						succeeded.add(result.id);
						countChange += Number(result.tag_added) - Number(result.tag_removed);
					} else {
						missing.add(result.id);
					}
				}
			}
		} catch {
			// Selections without a confirmed outcome remain available for retry.
		} finally {
			feed.filterItems((item) => !succeeded.has(item.id) && !missing.has(item.id));
			for (const id of succeeded) selected.delete(id);
			for (const id of missing) selected.delete(id);
			if (countChange) {
				tags = tags.map((tag) =>
					tag.name === tagName ? { ...tag, count: Math.max(0, tag.count + countChange) } : tag
				);
			}
			const saved = `${succeeded.size} ${succeeded.size === 1 ? 'file' : 'files'} ${action === 'accept' ? 'tagged' : 'rejected'}.`;
			notice = missing.size ? `${saved} ${missing.size} no longer available.` : saved;
			if (selected.size)
				feedbackError =
					'Some changes could not be saved. Those files are still selected; try again.';
			saving = false;
		}
	}
</script>

<TabNav active="tags" />

<div class="flex flex-col gap-6 p-4 md:flex-row md:items-start">
	<aside class="w-full shrink-0 md:sticky md:top-4 md:w-64" aria-label="Tags">
		<p class="mb-2 text-sm text-gray-500">Click a row to review its tag.</p>
		<input
			type="search"
			bind:value={tagFilter}
			placeholder="Filter tags…"
			aria-label="Filter tags"
			class="mb-3 w-full rounded border px-2 py-1 text-sm"
		/>
		{#if tagsError}<p role="alert" class="text-red-600">{tagsError}</p>{/if}
		<ul class="max-h-72 overflow-y-auto md:max-h-[calc(100vh-11rem)]">
			{#each visibleTags as tag, index (tag.name)}
				{@const disabled = disabledTags.has(tag.name)}
				<li
					class="relative flex items-center justify-between gap-3 rounded px-3 py-2"
					class:bg-blue-100={!disabled && active === tag.name}
					class:bg-gray-50={!disabled && active !== tag.name && index % 2 === 0}
					class:bg-gray-100={disabled}
					title={disabled ? 'This tag cannot be selected for review.' : undefined}
				>
					<button
						type="button"
						class="absolute inset-0 rounded focus-visible:ring-2 focus-visible:ring-blue-500 enabled:hover:bg-blue-500/10"
						aria-label={`Review ${tag.name}`}
						aria-pressed={active === tag.name}
						disabled={saving || disabled}
						onclick={() => selectTag(tag.name)}
					></button>
					<a
						href={`/?q=${encodeURIComponent(tag.name)}`}
						class="pointer-events-auto relative text-blue-500 visited:text-blue-500 hover:underline"
					>
						{tag.name}
					</a>
					<span class="pointer-events-none text-sm text-gray-500">{tag.count}</span>
				</li>
			{/each}
		</ul>
	</aside>

	<main class="min-w-0 flex-1">
		{#if !active}
			<p class="py-12 text-center text-gray-500">Select a tag row to find more media to tag.</p>
		{:else}
			<h1 class="mb-4 text-xl font-semibold">{active}</h1>
			<section aria-label="Representative media">
				<h2 class="mb-3 font-medium">Representative media</h2>
				<div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
					{#each representatives as item (item.id)}
						<a
							href={`/media/${item.id}`}
							class="overflow-hidden rounded bg-gray-100 focus-visible:ring-2 focus-visible:ring-blue-500"
						>
							<img
								src={item.url}
								alt={item.original_name}
								class={`aspect-square w-full object-contain ${mediaBorderClass(item.format)}`}
							/>
						</a>
					{/each}
				</div>
				{#if !loading && !representatives.length}<p class="text-sm text-gray-500">
						No examples with ready embeddings yet.
					</p>{/if}
			</section>

			<hr class="my-6 border-gray-200" />

			<section aria-label="Suggested media" aria-busy={loading || saving}>
				<div
					class="sticky top-0 z-10 mt-1 mb-3 flex flex-wrap items-center justify-between gap-x-6 gap-y-3 bg-white py-2"
				>
					<h2 class="font-medium">Suggested media</h2>
					<div class="ml-auto flex flex-wrap items-center justify-end gap-3">
						<span class="text-sm whitespace-nowrap">{selected.size} selected</span>
						<button
							class="rounded bg-blue-600 px-3 py-1.5 text-sm text-white disabled:opacity-40"
							disabled={!selected.size || saving || loading}
							onclick={() => apply('accept')}
						>
							Add tag
						</button>
						<button
							class="rounded border border-gray-300 px-3 py-1.5 text-sm disabled:opacity-40"
							disabled={!selected.size || saving || loading}
							onclick={() => apply('reject')}
						>
							Reject
						</button>
						<button
							class="text-sm text-blue-500 disabled:opacity-40"
							disabled={!media.length || saving || loading}
							onclick={() => {
								for (const item of media) selected.add(item.id);
							}}
						>
							Select all
						</button>
						<button
							class="text-sm text-gray-500 disabled:opacity-40"
							disabled={!selected.size || saving}
							onclick={() => selected.clear()}
						>
							Clear
						</button>
						{#if saving}<span class="text-sm text-gray-500">Saving…</span>{/if}
					</div>
				</div>
				{#if notice}<p role="status" class="mb-3 text-sm">{notice}</p>{/if}
				{#if error}
					<p role="alert" class="mb-3 text-red-600">{error}</p>
					{#if !selected.size}<button
							class="mb-3 text-blue-500"
							disabled={loading || saving}
							onclick={() => load(active)}
						>
							Try again
						</button>{/if}
				{/if}
				<div class="grid grid-cols-2 gap-3 lg:grid-cols-4 xl:grid-cols-5">
					{#each media as item (item.id)}
						<div
							class="relative overflow-hidden rounded border-2"
							class:border-blue-500={selected.has(item.id)}
							class:border-transparent={!selected.has(item.id)}
						>
							<button
								class="block w-full bg-gray-100 focus-visible:ring-2 focus-visible:ring-blue-500 focus-visible:ring-inset"
								aria-label={`Select ${item.original_name}`}
								aria-pressed={selected.has(item.id)}
								disabled={saving}
								onclick={() => toggle(item.id)}
							>
								<img
									src={item.url}
									alt={item.original_name}
									loading="lazy"
									class={`aspect-square w-full object-contain ${mediaBorderClass(item.format)}`}
								/>
								<span
									class="absolute top-2 left-2 flex h-6 w-6 items-center justify-center rounded border border-gray-400 bg-white text-blue-600"
									aria-hidden="true"
								>
									{selected.has(item.id) ? '✓' : ''}
								</span>
							</button>
							<a
								href={`/media/${item.id}`}
								class="block truncate px-2 py-1 text-xs text-blue-500 hover:underline"
								title={item.original_name}
							>
								View file
							</a>
						</div>
					{/each}
				</div>
				{#if loading}<p role="status" class="mt-4 text-gray-500">Loading media…</p>
				{:else if !media.length && !error}<p class="mt-4 text-gray-500">
						No suggestions available. Add tagged examples and wait for media processing to finish.
					</p>{/if}
				{#if nextCursor}<button
						class="mt-4 rounded border border-gray-300 px-4 py-2 disabled:opacity-40"
						disabled={loading || saving}
						onclick={() => load(active, true)}
					>
						Load more
					</button>{/if}
			</section>
		{/if}
	</main>
</div>
