<script lang="ts">
	import { onDestroy, untrack } from 'svelte';
	import { shouldPollMedia } from '#lib/utils/mediaLifecycle.ts';
	import { createPoller } from '#lib/utils/polling.svelte.ts';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import TabNav from '#lib/components/TabNav.svelte';
	import MediaGrid from '#lib/components/MediaGrid.svelte';
	import { fetchMediaDetail, deleteMedia, updateMediaTags, ApiError } from '#lib/api.ts';
	import type { MediaDetail } from '#lib/types/media.ts';
	import { isFormatVideo } from '#lib/utils/media_utils.ts';
	import TagAssistInput from '#lib/components/TagAssistInput.svelte';
	import TagRecommendations from '#lib/components/TagRecommendations.svelte';
	import ConfirmDialog from '#lib/components/ConfirmDialog.svelte';
	import { sendTagFeedback, type TagFeedbackAction } from '#lib/api.ts';

	let media = $state<MediaDetail | null>(null);
	const sortedTags = $derived(
		[...(media?.tags ?? [])].sort((a, b) => b.count - a.count || a.name.localeCompare(b.name))
	);
	let navigationHeight = $state(0);
	let tagsInput = $state('');
	let edit = $state(false);
	let mutation = $state<'idle' | 'saving' | 'deleting' | 'feedback'>('idle');
	let routeGeneration = 0;
	let mutationRevision = 0;
	let recommendationRevision = $state(0);
	const visionReady = $derived(
		media?.embeddings.some((entry) => entry.space === 'vision' && entry.status === 'ready') ?? false
	);
	onDestroy(() => {
		routeGeneration++;
	});
	let mediaLoadError = $state('');
	let mutationError = $state('');
	let confirmation: ConfirmDialog;
	let vectorSearchQuery = $state<string | null>(null);
	const hasVectorSearch = $derived(
		typeof vectorSearchQuery === 'string' && vectorSearchQuery.length > 0
	);
	const aspectRatio = $derived(
		media && media.width > 0 && media.height > 0 ? media.width / media.height : null
	);

	function applyMediaDetail(detail: MediaDetail) {
		media = detail;
		if (!edit) tagsInput = detail.tags.map((t) => t.name.replace(/ /g, '_')).join(' ');
		const embedding =
			detail.embeddings.find((entry) => entry.space === 'vision' && entry.status === 'ready') ??
			detail.embeddings.find((entry) => entry.status === 'ready');
		vectorSearchQuery = embedding ? `media:${embedding.space}:${detail.id}` : null;
	}

	type MediaPollResult = { skipped: true } | { skipped: false; detail: MediaDetail };
	let activeId = '';
	let activeGeneration = 0;

	const mediaPoller = createPoller<MediaPollResult>({
		intervalMs: 1000,
		maxFailures: 3,
		shouldRetryError: (err) => !(err instanceof ApiError && err.status === 404),
		poll: async (signal) => {
			const id = activeId;
			if (!id) return { skipped: true };
			if (mutation !== 'idle') return { skipped: true };
			const revision = mutationRevision;
			try {
				const detail = await fetchMediaDetail(id, signal);
				if (revision !== mutationRevision || mutation !== 'idle') return { skipped: true };
				return { skipped: false, detail };
			} catch (err) {
				if (!signal.aborted && mutation !== 'idle') return { skipped: true };
				throw err;
			}
		},
		onData: (result) => {
			if (!isCurrent(activeId, activeGeneration)) return false;
			if (result.skipped) return true;
			applyMediaDetail(result.detail);
			mediaLoadError = '';
			return shouldPollMedia(result.detail);
		},
		onError: (err) => {
			if (!isCurrent(activeId, activeGeneration)) return;
			console.error('failed to load media', err);
			mediaLoadError =
				err instanceof ApiError && err.status === 404
					? 'Media not found.'
					: 'Could not load media. Please try again.';
		}
	});

	$effect(() => {
		const id = page.params.id;
		if (!id) return;
		const generation = ++routeGeneration;
		activeId = id;
		activeGeneration = generation;
		mutationRevision++;
		mutation = 'idle';
		media = null;
		mediaLoadError = '';
		mutationError = '';
		vectorSearchQuery = null;
		edit = false;
		untrack(() => void mediaPoller.start());
		return () => {
			mediaPoller.stop();
		};
	});

	function isCurrent(id: string, generation: number) {
		return generation === routeGeneration && page.params.id === id;
	}

	async function refreshAfterTagChange(id: string, generation: number) {
		if (!isCurrent(id, generation)) return;
		try {
			const detail = await fetchMediaDetail(id);
			if (!isCurrent(id, generation)) return;
			edit = false;
			applyMediaDetail(detail);
		} finally {
			if (isCurrent(id, generation)) recommendationRevision++;
		}
	}

	function confirmRemoval() {
		if (!media || mutation !== 'idle') return;
		const id = media.id;
		const generation = routeGeneration;
		void confirmation.show('Delete this media?', 'Delete', () => void remove(id, generation));
	}

	async function remove(id: string, generation: number) {
		if (!isCurrent(id, generation) || mutation !== 'idle') return;
		mutationError = '';
		mutation = 'deleting';
		mutationRevision++;
		try {
			await deleteMedia(id);
			if (isCurrent(id, generation)) await goto('/');
		} catch (err) {
			if (isCurrent(id, generation)) {
				console.error('delete failed', err);
				mutationError = 'Could not delete the media. Please try again.';
			}
		} finally {
			if (isCurrent(id, generation)) mutation = 'idle';
		}
	}

	async function saveTags() {
		if (!media || mutation !== 'idle') return;
		const id = media.id;
		const generation = routeGeneration;
		const tags = tagsInput.split(/\s+/).filter((t) => t.length > 0);
		mutationError = '';
		mutation = 'saving';
		mutationRevision++;
		let saved = false;
		try {
			await updateMediaTags(id, tags);
			saved = true;
			await refreshAfterTagChange(id, generation);
		} catch (err) {
			if (isCurrent(id, generation)) {
				console.error('failed to save tags', err);
				mutationError = saved
					? 'Tags were saved. Reload the page to see the updated tags.'
					: 'Could not save the tags. Please try again.';
			}
		} finally {
			if (isCurrent(id, generation)) {
				mutationRevision++;
				mutation = 'idle';
			}
		}
	}

	async function feedbackTag(tag: string, action: TagFeedbackAction) {
		if (!media || edit || mutation !== 'idle') return;
		const id = media.id;
		const generation = routeGeneration;
		mutation = 'feedback';
		mutationRevision++;
		try {
			await sendTagFeedback(id, tag, action);
			await refreshAfterTagChange(id, generation);
		} finally {
			if (isCurrent(id, generation)) mutation = 'idle';
		}
	}

	function formatDate(date: string): string {
		return new Date(date).toLocaleDateString(undefined, {
			day: '2-digit',
			month: 'short',
			year: 'numeric'
		});
	}
</script>

<div class="media-navigation" bind:clientHeight={navigationHeight}>
	<TabNav active="media" />
</div>
<ConfirmDialog bind:this={confirmation} />
{#if mutationError}<p role="alert" class="px-4 pt-3 text-sm text-red-600">{mutationError}</p>{/if}

{#if mediaLoadError}
	<p role="alert" class="p-4 text-sm text-red-600">{mediaLoadError}</p>
{:else if !media}
	<p role="status" class="p-4 text-sm text-gray-500">Loading media...</p>
{:else if media.status === 'failed'}
	<p role="alert" class="p-4 text-sm text-red-600">
		Media processing failed. Try repairing the collection in Settings.
	</p>
{:else if media.status !== 'ready'}
	<p role="status" class="p-4 text-sm text-gray-500">
		{media.status === 'retrying' ? 'Processing interrupted. Retrying...' : 'Processing media...'}
	</p>
{/if}

{#if media && media.status !== 'ready'}
	<button
		class="m-4 rounded bg-red-500 px-4 py-2 text-white"
		disabled={mutation !== 'idle'}
		onclick={confirmRemoval}
	>
		{mutation === 'deleting' ? 'Deleting...' : 'Delete media'}
	</button>
{/if}

{#if media && media.status === 'ready'}
	<div
		class="flex flex-col px-4 pb-4"
		style={aspectRatio !== null
			? `--media-height: calc(100dvh - ${navigationHeight}px - 2rem); --media-aspect-ratio: ${aspectRatio}`
			: `--media-height: calc(100dvh - ${navigationHeight}px - 2rem)`}
	>
		<div class="flex flex-row items-start gap-6 py-4">
			<div class="flex w-60 shrink-0 flex-col gap-4">
				<div class="text-sm">
					<p class="font-semibold">Tags</p>
					{#if media.tags.length}
						<ul class="ml-4 list-disc">
							{#each sortedTags as t (t.name)}
								<li>
									<a
										href={`/?q=${encodeURIComponent(t.name)}`}
										class="text-blue-500 visited:text-blue-500 hover:underline"
									>
										{t.name} ({t.count})
									</a>
								</li>
							{/each}
						</ul>
					{:else}
						<p class="text-gray-500">No tags yet.</p>
					{/if}
				</div>
				<div class="flex flex-col gap-3">
					<button
						class="rounded bg-blue-500 px-4 py-2 text-white"
						disabled={mutation !== 'idle'}
						onclick={() => (edit = !edit)}
					>
						{edit ? 'Cancel' : 'Edit'} tags
					</button>
					{#if edit}
						<div class="flex flex-col gap-2">
							<label for="tags-input" class="font-semibold">Tags</label>
							<TagAssistInput
								id="tags-input"
								bind:value={tagsInput}
								disabled={mutation !== 'idle'}
								inputClass="w-full rounded border px-2 py-1"
							/>
							<button
								class="self-start rounded bg-green-500 px-4 py-2 text-white"
								disabled={mutation !== 'idle'}
								onclick={saveTags}
							>
								{mutation === 'saving' ? 'Saving...' : 'Save changes'}
							</button>
						</div>
					{/if}
				</div>
				{#key media.id}
					<TagRecommendations
						mediaId={media.id}
						{visionReady}
						refreshRevision={recommendationRevision}
						disabled={edit || mutation !== 'idle'}
						onfeedback={feedbackTag}
					/>
				{/key}
				<div class="text-sm">
					{#if media.original_name}
						<p class="break-all">Original name: {media.original_name}</p>
					{/if}
					<p>Format: {media.format}</p>
					<p>Size: {(media.size / 1024 / 1024).toFixed(2)} MB</p>
					<p>Dimensions: {media.width}×{media.height}</p>
					{#each media.dates as d (d.name)}
						<p>
							{d.name} date: {formatDate(d.value)}
						</p>
					{/each}
				</div>
				<button
					class="self-start rounded bg-[#b85c5c] p-2 text-white hover:bg-[#a34d4d] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[#b85c5c] disabled:opacity-50"
					aria-label={mutation === 'deleting' ? 'Deleting media...' : 'Delete media'}
					title={mutation === 'deleting' ? 'Deleting media...' : 'Delete media'}
					aria-busy={mutation === 'deleting'}
					disabled={mutation !== 'idle'}
					onclick={confirmRemoval}
				>
					<svg
						xmlns="http://www.w3.org/2000/svg"
						width="20"
						height="20"
						viewBox="0 0 24 24"
						fill="none"
						stroke="currentColor"
						stroke-width="1.75"
						stroke-linecap="round"
						stroke-linejoin="round"
						aria-hidden="true"
					>
						<path
							d="M3 6h18M9 6V4a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2M5 6l1 14a1 1 0 0 0 1 1h10a1 1 0 0 0 1-1l1-14M10 10v7M14 10v7"
						/>
					</svg>
				</button>
			</div>

			<div class="flex min-w-0 flex-1 flex-col items-center">
				{#if isFormatVideo(media.format)}
					<!-- svelte-ignore a11y_media_has_caption -->
					<video
						controls
						loop
						playsinline
						src={media.url}
						class={aspectRatio !== null ? 'media-file media-file-sized' : 'media-file'}
					></video>
				{:else}
					<!-- svelte-ignore a11y_missing_attribute -->
					<img
						src={media.url}
						class={aspectRatio !== null ? 'media-file media-file-sized' : 'media-file'}
					/>
				{/if}
			</div>
		</div>

		<div class="flex flex-col gap-4 border-t pt-4">
			<h2 class="text-lg font-semibold">Similar media</h2>
			{#if hasVectorSearch}
				{#key vectorSearchQuery}
					<MediaGrid query="" vectorQuery={vectorSearchQuery ?? undefined} />
				{/key}
			{:else if shouldPollMedia(media)}
				<p role="status" class="text-sm text-gray-500">Preparing similar media...</p>
			{:else if media.embeddings.some((entry) => entry.status === 'failed')}
				<p role="alert" class="text-sm text-red-600">Embedding generation failed.</p>
			{:else}
				<p class="text-sm text-gray-500">
					{media.embedding_availability === 'unavailable'
						? 'Similarity search is unavailable on this server.'
						: 'No embedding is available. Try repairing the collection in Settings.'}
				</p>
			{/if}
		</div>
	</div>
{/if}

<style>
	.media-file {
		max-width: 100%;
		max-height: var(--media-height);
		width: auto;
		height: auto;
		object-fit: contain;
	}

	.media-file-sized {
		width: min(100%, calc(var(--media-height) * var(--media-aspect-ratio)));
		aspect-ratio: var(--media-aspect-ratio);
	}

	.media-navigation :global(> div) {
		margin-bottom: 0;
	}
</style>
