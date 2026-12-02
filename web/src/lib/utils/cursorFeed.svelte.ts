import { SvelteSet } from 'svelte/reactivity';
import { createRequest } from './request.svelte';

export interface CursorPage<Item> {
	items: Item[];
	nextCursor: string;
}

export function mergeUniqueById<Item extends { id: string }>(
	current: readonly Item[],
	incoming: readonly Item[],
	append: boolean
): Item[] {
	if (!append) return [...incoming];
	const existing = new SvelteSet(current.map((item) => item.id));
	return [...current, ...incoming.filter((item) => !existing.has(item.id))];
}

/** Component-scoped cursor feed shared by search grids and tag review lists. */
export function createCursorFeed<Item extends { id: string }, Response>(
	extract: (response: Response) => CursorPage<Item>
) {
	let items = $state<Item[]>([]);
	let nextCursor = $state('');
	const request = createRequest<Response>();

	async function load(
		fetcher: (cursor: string, signal: AbortSignal) => Promise<Response>,
		options?: { append?: boolean; onSuccess?: (response: Response, append: boolean) => void }
	) {
		const append = options?.append ?? false;
		if (append && request.loading) return;
		const cursor = append ? nextCursor : '';
		if (!append) {
			items = [];
			nextCursor = '';
		}
		await request.run(
			(signal) => fetcher(cursor, signal),
			(response) => {
				const page = extract(response);
				items = mergeUniqueById(items, page.items, append);
				nextCursor = page.nextCursor;
				options?.onSuccess?.(response, append);
			}
		);
	}

	function reset() {
		request.cancel();
		items = [];
		nextCursor = '';
	}

	function restore(savedItems: Item[], savedCursor: string) {
		request.cancel();
		items = savedItems;
		nextCursor = savedCursor;
	}

	function filterItems(predicate: (item: Item) => boolean) {
		items = items.filter(predicate);
	}

	return {
		get items() {
			return items;
		},
		get nextCursor() {
			return nextCursor;
		},
		get loading() {
			return request.loading;
		},
		get error() {
			return request.error;
		},
		clearError: request.clearError,
		cancel: request.cancel,
		load,
		reset,
		restore,
		filterItems
	};
}
