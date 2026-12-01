<script lang="ts">
	import { onDestroy } from 'svelte';
	import Masonry from '$lib/components/media_grid/Masonry.svelte';
	import { fetchMediaIngestion, MEDIA_BATCH_SIZE, uploadMedia } from '$lib/api';
	import type { MediaPreviewItem, ProcessingStatus } from '$lib/types/media';
	import { isProcessing } from '$lib/utils/mediaLifecycle';
	import { toMediaPreview } from '$lib/utils/media_utils';
	import formats from '$lib/media-formats.json';

	const supportedTypes = formats.flatMap((format) => format.types);
	const supportedExtensions = new Set(formats.flatMap((format) => format.extensions));
	const statusLabels: Record<ProcessingStatus | 'missing', string> = {
		queued: 'Queued',
		processing: 'Processing…',
		retrying: 'Retrying…',
		ready: 'Ready',
		failed: 'Processing failed',
		missing: 'No longer available'
	};

	interface UploadedItem {
		id: string;
		name: string;
		size: number;
		status: keyof typeof statusLabels;
		preview?: MediaPreviewItem;
	}

	let fileInput: HTMLInputElement | null = $state(null);
	let uploaded = $state<UploadedItem[]>([]);
	let uploading = $state(false);
	let dragDepth = $state(0);
	let failures = $state<string[]>([]);
	let skipped = $state(0);
	let checkError = $state(false);
	const pendingFiles: File[] = [];
	const uploadedCount = $derived(uploaded.length);
	const totalMegabytes = $derived(
		uploaded.reduce((sum, item) => sum + item.size, 0) / (1024 * 1024)
	);
	const previews = $derived(uploaded.flatMap((item) => (item.preview ? [item.preview] : [])));

	const progress = new AbortController();
	let checkTimer: ReturnType<typeof setTimeout> | undefined;
	let checking = false;
	onDestroy(() => {
		progress.abort();
		clearTimeout(checkTimer);
	});

	function isSupportedFile(file: File): boolean {
		if (supportedTypes.includes(file.type)) return true;
		if (file.type && file.type !== 'application/octet-stream') return false;
		const dot = file.name.lastIndexOf('.');
		return dot >= 0 && supportedExtensions.has(file.name.slice(dot + 1).toLowerCase());
	}

	function scheduleCheck() {
		if (checking || checkTimer !== undefined || checkError || progress.signal.aborted) return;
		if (!uploaded.some((item) => item.status !== 'missing' && isProcessing(item.status))) return;
		checkTimer = setTimeout(() => {
			checkTimer = undefined;
			void checkPreviews();
		}, 1500);
	}

	async function checkPreviews() {
		if (checking || progress.signal.aborted) return;
		checking = true;
		checkError = false;
		const pending = uploaded.filter(
			(item) => item.status !== 'missing' && isProcessing(item.status)
		);
		try {
			for (let i = 0; i < pending.length; i += MEDIA_BATCH_SIZE) {
				const batch = pending.slice(i, i + MEDIA_BATCH_SIZE);
				const requested = new Set(batch);
				const states = await fetchMediaIngestion(
					batch.map((item) => item.id),
					progress.signal
				);
				if (progress.signal.aborted) return;
				const byId = new Map(states.map((state) => [state.id, state]));
				uploaded = uploaded.map((item) => {
					if (!requested.has(item)) return item;
					const state = byId.get(item.id);
					return {
						...item,
						status: state?.status ?? 'missing',
						preview: state?.status === 'ready' ? toMediaPreview(state) : undefined
					};
				});
			}
		} catch {
			if (!progress.signal.aborted) checkError = true;
		} finally {
			checking = false;
			scheduleCheck();
		}
	}

	async function upload(files: File[]) {
		if (!files.length || progress.signal.aborted) return;
		pendingFiles.push(...files);
		if (uploading) return;
		uploading = true;
		failures = [];
		skipped = 0;
		async function uploadNext() {
			while (pendingFiles.length && !progress.signal.aborted) {
				const file = pendingFiles.shift()!;
				if (!isSupportedFile(file)) {
					failures.push(`${file.name} (unsupported format)`);
					continue;
				}
				try {
					const { id, existed } = await uploadMedia(file);
					if (progress.signal.aborted) return;
					if (existed) {
						skipped++;
						continue;
					}
					uploaded = [
						...uploaded.filter((item) => item.id !== id),
						{ id, name: file.name, size: file.size, status: 'queued' }
					];
					scheduleCheck();
				} catch {
					if (!progress.signal.aborted) failures.push(file.name);
				}
			}
		}
		try {
			await Promise.all(Array.from({ length: 3 }, uploadNext));
		} finally {
			uploading = false;
		}
	}

	function selectFiles() {
		const files = Array.from(fileInput?.files ?? []);
		if (fileInput) fileInput.value = '';
		void upload(files);
	}

	function pasteFiles(event: ClipboardEvent) {
		const files = Array.from(event.clipboardData?.files ?? []);
		if (!files.length) return;
		event.preventDefault();
		void upload(files);
	}

	function isFileDrag(event: DragEvent) {
		return Array.from(event.dataTransfer?.types ?? []).includes('Files');
	}

	function dragEnter(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		dragDepth += 1;
	}

	function dragOver(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		if (event.dataTransfer) event.dataTransfer.dropEffect = 'copy';
	}

	function dragLeave(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		dragDepth = Math.max(0, dragDepth - 1);
	}

	function dropFiles(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		dragDepth = 0;
		void upload(Array.from(event.dataTransfer?.files ?? []));
	}

	function trigger() {
		fileInput?.click();
	}
</script>

<svelte:window onpaste={pasteFiles} />

<div
	class="mx-auto w-[calc(100%-2rem)] max-w-7xl cursor-pointer rounded-2xl border-2 border-dashed p-8 text-center transition-colors sm:w-[calc(100%-4rem)] {dragDepth >
	0
		? 'border-blue-500 bg-blue-50'
		: 'border-gray-300'}"
	onclick={trigger}
	onkeydown={(event) => {
		if (event.key === 'Enter' || event.key === ' ') {
			event.preventDefault();
			trigger();
		}
	}}
	ondragenter={dragEnter}
	ondragover={dragOver}
	ondragleave={dragLeave}
	ondrop={dropFiles}
	role="button"
	aria-label="Upload files"
	aria-busy={uploading}
	tabindex="0"
>
	<svg
		class="mx-auto mb-4 h-16 w-16 text-gray-400"
		viewBox="0 0 24 24"
		fill="none"
		stroke="currentColor"
		stroke-width="1.5"
		stroke-linecap="round"
		stroke-linejoin="round"
		aria-hidden="true"
	>
		<path d="M12 16V3m-5 5 5-5 5 5M4 16v4a1 1 0 0 0 1 1h14a1 1 0 0 0 1-1v-4" />
	</svg>
	<p class="text-gray-500">Upload</p>
	<p class="mt-2 text-sm text-gray-500">drag or paste</p>
</div>
<input
	type="file"
	accept={[...supportedTypes, ...Array.from(supportedExtensions, (ext) => `.${ext}`)].join(', ')}
	class="hidden"
	bind:this={fileInput}
	multiple
	onchange={selectFiles}
/>

{#if uploading || skipped}
	<p class="mt-4 text-sm text-gray-600" role="status">
		{uploading ? 'Uploading…' : ''}
		{skipped ? `Skipped ${skipped} existing ${skipped === 1 ? 'file' : 'files'}.` : ''}
	</p>
{/if}
{#if failures.length}
	<p class="mt-4 text-sm text-red-600" role="alert">
		Failed to upload {failures.length}
		{failures.length === 1 ? 'file' : 'files'}.
		{failures.slice(0, 10).join(', ')}{failures.length > 10 ? ', …' : ''}
	</p>
{/if}
{#if checkError}
	<div class="mt-4 flex items-center gap-2 text-sm text-red-600">
		<p role="alert">Could not check upload progress.</p>
		<button type="button" class="underline" onclick={checkPreviews}>Retry</button>
	</div>
{/if}

{#if uploadedCount}
	<div class="mt-6 space-y-4">
		<section class="rounded border border-gray-200 bg-white p-4 shadow-sm">
			<h2 class="mb-2 font-semibold text-gray-800">Upload history</h2>
			<p class="mb-2 text-sm text-gray-600">
				Uploaded {uploadedCount}
				{uploadedCount === 1 ? 'file' : 'files'} · {totalMegabytes.toFixed(2)} MB total
			</p>
			<ul class="max-h-60 space-y-1 overflow-y-auto text-sm text-gray-600">
				{#each uploaded as item (item.id)}
					<li class="flex flex-wrap justify-between gap-2">
						{#if item.status === 'missing'}
							<span>{item.name}</span>
						{:else}
							<a href={`/media/${item.id}`} class="font-medium text-gray-800 hover:underline">
								{item.name}
							</a>
						{/if}
						<span>{statusLabels[item.status]} · {(item.size / (1024 * 1024)).toFixed(2)} MB</span>
					</li>
				{/each}
			</ul>
		</section>
		{#if previews.length}<Masonry items={previews} />{/if}
	</div>
{/if}
