import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const lifecycle = vi.hoisted(() => ({
	cleanup: [] as (() => void)[],
	tracking: false
}));
vi.mock('svelte', () => ({
	onDestroy: (fn: () => void) => lifecycle.cleanup.push(fn),
	untrack: <T>(fn: () => T) => {
		const previous = lifecycle.tracking;
		lifecycle.tracking = false;
		try {
			return fn();
		} finally {
			lifecycle.tracking = previous;
		}
	}
}));
import { createPoller, waitForInterval } from './polling.svelte';

beforeEach(() => {
	lifecycle.tracking = false;
	vi.useFakeTimers();
});

afterEach(() => {
	lifecycle.cleanup.splice(0).forEach((cleanup) => cleanup());
	vi.useRealTimers();
});

describe('polling helpers', () => {
	it('cancels interval waits immediately when aborted', async () => {
		const controller = new AbortController();
		const pending = waitForInterval(5000, controller.signal);
		controller.abort();
		await expect(pending).resolves.toBe(false);
	});

	it('polls until completion and cancels sleep cleanly on stop', async () => {
		let count = 0;
		const seen: number[] = [];
		const poller = createPoller({
			intervalMs: 1000,
			poll: async () => ++count,
			onData: (value) => {
				seen.push(value);
				return value < 3;
			}
		});

		const run = poller.start();
		await vi.advanceTimersByTimeAsync(0);
		expect(seen).toEqual([1]);
		expect(poller.active).toBe(true);

		await vi.advanceTimersByTimeAsync(1000);
		expect(seen).toEqual([1, 2]);

		await vi.advanceTimersByTimeAsync(1000);
		await run;
		expect(seen).toEqual([1, 2, 3]);
		expect(poller.active).toBe(false);
	});

	it('retries transient errors up to maxFailures unless marked non-retryable', async () => {
		let attempt = 0;
		const onError = vi.fn();
		const poller = createPoller({
			intervalMs: 500,
			maxFailures: 3,
			shouldRetryError: (err) => !(err instanceof Error && err.message === 'fatal'),
			poll: async () => {
				attempt++;
				if (attempt < 3) throw new Error('transient');
				return 'ok';
			},
			onData: () => false,
			onError
		});

		const recovered = poller.start();
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(500);
		await vi.advanceTimersByTimeAsync(500);
		await recovered;
		expect(attempt).toBe(3);
		expect(onError).not.toHaveBeenCalled();

		const fatalPoller = createPoller({
			intervalMs: 500,
			maxFailures: 3,
			shouldRetryError: (err) => !(err instanceof Error && err.message === 'fatal'),
			poll: async () => {
				throw new Error('fatal');
			},
			onData: () => true,
			onError
		});
		await fatalPoller.start();
		expect(onError).toHaveBeenCalledOnce();
		expect(fatalPoller.active).toBe(false);
	});

	it('stops polling and aborts active requests on unmount', async () => {
		let signal!: AbortSignal;
		let finish!: () => void;
		const onData = vi.fn(() => true);
		const poller = createPoller({
			intervalMs: 1000,
			poll: (s) => {
				signal = s;
				return new Promise<string>((resolve) => {
					finish = () => resolve('late');
				});
			},
			onData
		});

		const run = poller.start();
		expect(signal.aborted).toBe(false);
		lifecycle.cleanup.at(-1)!();
		expect(signal.aborted).toBe(true);
		expect(poller.active).toBe(false);
		finish();
		await run;
		expect(onData).not.toHaveBeenCalled();
	});

	it('untracks synchronous poll reads and ignores start calls after unmount', async () => {
		let trackedReads = 0;
		const poll = vi.fn(async () => {
			if (lifecycle.tracking) trackedReads++;
			return 'ok';
		});
		const poller = createPoller({
			intervalMs: 1000,
			poll,
			onData: () => false
		});

		lifecycle.tracking = true;
		const run = poller.start();
		lifecycle.tracking = false;
		await run;
		expect(trackedReads).toBe(0);
		expect(poll).toHaveBeenCalledOnce();

		lifecycle.cleanup.at(-1)!();
		await poller.start();
		expect(poll).toHaveBeenCalledOnce();
		expect(poller.active).toBe(false);
	});
});
