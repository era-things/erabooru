<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import {
		startMediaRepair,
		fetchMediaRepair,
		metadataExportURL,
		importMediaTags,
		ApiError
	} from '#lib/api.ts';
	import type { RepairScan } from '#lib/api.ts';
	import { createPoller } from '#lib/utils/polling.svelte.ts';
	import ConfirmDialog from '#lib/components/ConfirmDialog.svelte';

	const repairJobStorageKey = 'erabooru:repair_job_id';

	let fileInput: HTMLInputElement;
	let confirmation: ConfirmDialog;
	let importing = $state(false);
	let importResult = $state<{ text: string; error: boolean }>();
	let startingRepair = $state(false);
	let activeRepairJobId = $state<number | null>(null);
	let repairStatus = $state('');
	let repairCheckFailed = $state(false);
	const repairRequests = new AbortController();

	function readStoredRepairJobId(): number | null {
		if (typeof sessionStorage === 'undefined') return null;
		const raw = sessionStorage.getItem(repairJobStorageKey);
		if (!raw) return null;
		const parsed = Number(raw);
		return Number.isInteger(parsed) && parsed > 0 ? parsed : null;
	}

	function setActiveRepairJob(id: number | null) {
		activeRepairJobId = id;
		if (typeof sessionStorage === 'undefined') return;
		if (id === null) {
			sessionStorage.removeItem(repairJobStorageKey);
		} else {
			sessionStorage.setItem(repairJobStorageKey, String(id));
		}
	}

	function applyRepairScan(job: RepairScan): boolean {
		repairCheckFailed = false;
		if (job.state === 'completed') {
			const result = job.result;
			const count = result
				? result.processing_jobs + result.embedding_jobs + result.cleanup_jobs
				: 0;
			repairStatus = count
				? `Repair scan complete. Queued ${count} background ${count === 1 ? 'job' : 'jobs'}.`
				: 'Repair scan complete. No work needed to be queued.';
			setActiveRepairJob(null);
			return false;
		}
		if (job.state === 'discarded' || job.state === 'cancelled') {
			repairStatus = 'The repair scan did not finish. You can start it again.';
			setActiveRepairJob(null);
			return false;
		}
		if (job.state === 'running') {
			repairStatus = 'Scanning the collection…';
		} else if (job.state === 'retryable') {
			repairStatus = 'The repair scan was interrupted. Waiting to retry…';
		} else {
			repairStatus = 'The repair scan is queued.';
		}
		return true;
	}

	const repairPoller = createPoller<RepairScan>({
		intervalMs: 2000,
		maxFailures: 3,
		shouldRetryError: (err) => !(err instanceof ApiError && err.status === 404),
		poll: (signal) => {
			if (activeRepairJobId === null) return Promise.reject(new Error('No active repair job'));
			return fetchMediaRepair(activeRepairJobId, signal);
		},
		onData: applyRepairScan,
		onError: (err) => {
			if (err instanceof ApiError && err.status === 404) {
				setActiveRepairJob(null);
				repairCheckFailed = false;
				repairStatus = 'The previous repair scan is no longer available. You can start it again.';
				return;
			}
			repairCheckFailed = true;
			repairStatus = `Could not check the repair scan. ${err}`;
		}
	});

	const repairing = $derived(startingRepair || repairPoller.active);

	onDestroy(() => {
		repairRequests.abort();
	});

	onMount(() => {
		const storedRepairJobId = readStoredRepairJobId();
		if (storedRepairJobId !== null) {
			activeRepairJobId = storedRepairJobId;
			void repairPoller.start(0);
		}
	});

	async function regenerate() {
		if (repairing) return;
		startingRepair = true;
		repairCheckFailed = false;
		try {
			const job = await startMediaRepair(repairRequests.signal);
			if (repairRequests.signal.aborted) return;
			setActiveRepairJob(job.job_id);
			if (applyRepairScan(job)) {
				void repairPoller.start(2000);
			}
		} catch (err) {
			if (!repairRequests.signal.aborted) {
				repairCheckFailed = activeRepairJobId !== null;
				repairStatus = `Could not start the repair scan. ${err}`;
			}
		} finally {
			startingRepair = false;
		}
	}

	function retryRepairStatus() {
		if (activeRepairJobId === null || repairing) return;
		repairCheckFailed = false;
		void repairPoller.start(0);
	}

	async function importTags(event: Event) {
		const input = event.target as HTMLInputElement;
		const file = input.files && input.files[0];
		if (!file || importing) return;
		importing = true;
		importResult = undefined;
		try {
			const count = await importMediaTags(file);
			importResult = {
				text: `Import complete. Restored ${count} metadata ${count === 1 ? 'record' : 'records'}.`,
				error: false
			};
		} catch (err) {
			importResult = { text: `Could not import metadata. ${err}`, error: true };
		} finally {
			input.value = '';
			importing = false;
		}
	}
</script>

<ConfirmDialog bind:this={confirmation} />

<div class="space-y-3">
	<div class="flex flex-wrap gap-2">
		<button
			class="rounded border px-3 py-1"
			onclick={() =>
				confirmation.show(
					'Scan the collection and retry incomplete processing?',
					'Repair',
					regenerate
				)}
			disabled={repairing}
		>
			Repair media processing
		</button>
		<a class="rounded border px-3 py-1" href={metadataExportURL} download>Export metadata</a>
		<button class="rounded border px-3 py-1" onclick={() => fileInput.click()} disabled={importing}>
			{importing ? 'Importing…' : 'Import metadata'}
		</button>
		<input type="file" bind:this={fileInput} accept=".gz" class="hidden" onchange={importTags} />
	</div>
	{#if repairStatus}
		<div class="flex flex-wrap items-center gap-2 text-sm">
			<p role={repairCheckFailed ? 'alert' : 'status'} class:text-red-600={repairCheckFailed}>
				{repairStatus}
			</p>
			{#if repairCheckFailed && activeRepairJobId !== null && !repairing}
				<button type="button" class="underline" onclick={retryRepairStatus}>Retry check</button>
			{/if}
		</div>
	{/if}
	{#if importResult}
		<p
			role={importResult.error ? 'alert' : 'status'}
			class="text-sm"
			class:text-red-600={importResult.error}
		>
			{importResult.text}
		</p>
	{/if}
	<p class="text-sm text-gray-500">
		Export assigned and rejected tags, dates, and original filenames. Media files are not included.
	</p>
</div>
