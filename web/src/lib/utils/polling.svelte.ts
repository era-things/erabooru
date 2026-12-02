import { onDestroy, untrack } from 'svelte';

export function waitForInterval(ms: number, signal?: AbortSignal): Promise<boolean> {
	if (signal?.aborted) return Promise.resolve(false);
	if (ms <= 0) return Promise.resolve(true);
	return new Promise((resolve) => {
		const onAbort = () => {
			clearTimeout(timer);
			resolve(false);
		};
		const timer = setTimeout(() => {
			signal?.removeEventListener('abort', onAbort);
			resolve(true);
		}, ms);
		signal?.addEventListener('abort', onAbort, { once: true });
	});
}

export interface PollerOptions<T> {
	intervalMs: number;
	maxFailures?: number;
	shouldRetryError?: (err: unknown) => boolean;
	poll: (signal: AbortSignal) => Promise<T>;
	onData: (value: T) => boolean | void;
	onError?: (err: unknown) => void;
}

/** Component-scoped poller whose waits and HTTP requests abort cleanly on stop or unmount. */
export function createPoller<T>(options: PollerOptions<T>) {
	let active = $state(false);
	let controller: AbortController | undefined;
	let runId = 0;
	let destroyed = false;

	function stop() {
		runId++;
		controller?.abort();
		controller = undefined;
		active = false;
	}

	onDestroy(() => {
		destroyed = true;
		stop();
	});

	async function start(initialDelayMs = 0) {
		if (destroyed) return;
		stop();
		const id = runId;
		const request = new AbortController();
		controller = request;
		active = true;
		let failures = 0;
		const maxFailures = Math.max(1, options.maxFailures ?? 1);

		try {
			if (initialDelayMs > 0) {
				const ready = await waitForInterval(initialDelayMs, request.signal);
				if (!ready || id !== runId) return;
			}
			while (id === runId && !request.signal.aborted) {
				try {
					const value = await untrack(() => options.poll(request.signal));
					if (id !== runId || request.signal.aborted) return;
					failures = 0;
					const keepGoing = untrack(() => options.onData(value));
					if (!keepGoing || id !== runId || request.signal.aborted) return;
				} catch (err) {
					if (id !== runId || request.signal.aborted) return;
					failures += 1;
					const retryable = failures < maxFailures && (options.shouldRetryError?.(err) ?? true);
					if (!retryable) {
						untrack(() => options.onError?.(err));
						return;
					}
				}
				const continued = await waitForInterval(options.intervalMs, request.signal);
				if (!continued) return;
			}
		} finally {
			if (id === runId) {
				if (controller === request) controller = undefined;
				active = false;
			}
		}
	}

	return {
		get active() {
			return active;
		},
		start,
		stop
	};
}
