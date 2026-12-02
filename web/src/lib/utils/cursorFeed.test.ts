import { afterEach, describe, expect, it, vi } from 'vitest';

const lifecycle = vi.hoisted(() => ({ cleanup: [] as (() => void)[] }));
vi.mock('svelte', () => ({ onDestroy: (fn: () => void) => lifecycle.cleanup.push(fn) }));
import { createCursorFeed, mergeUniqueById } from './cursorFeed.svelte';

afterEach(() => lifecycle.cleanup.splice(0).forEach((cleanup) => cleanup()));

describe('cursor feed helpers', () => {
	it('deduplicates items when appending cursor pages', () => {
		expect(mergeUniqueById([{ id: 'a' }, { id: 'b' }], [{ id: 'b' }, { id: 'c' }], true)).toEqual([
			{ id: 'a' },
			{ id: 'b' },
			{ id: 'c' }
		]);
		expect(mergeUniqueById([{ id: 'a' }], [{ id: 'b' }], false)).toEqual([{ id: 'b' }]);
	});

	it('loads initial and paginated pages while preserving restore/filter helpers', async () => {
		const feed = createCursorFeed((res: { media: { id: string }[]; next_cursor: string }) => ({
			items: res.media,
			nextCursor: res.next_cursor
		}));

		await feed.load(async (cursor) => {
			expect(cursor).toBe('');
			return { media: [{ id: '1' }, { id: '2' }], next_cursor: 'c2' };
		});
		expect(feed.items).toEqual([{ id: '1' }, { id: '2' }]);
		expect(feed.nextCursor).toBe('c2');

		await feed.load(
			async (cursor) => {
				expect(cursor).toBe('c2');
				return { media: [{ id: '2' }, { id: '3' }], next_cursor: '' };
			},
			{ append: true }
		);
		expect(feed.items).toEqual([{ id: '1' }, { id: '2' }, { id: '3' }]);
		expect(feed.nextCursor).toBe('');

		feed.filterItems((item) => item.id !== '2');
		expect(feed.items).toEqual([{ id: '1' }, { id: '3' }]);

		feed.restore([{ id: '9' }], 'c9');
		expect(feed.items).toEqual([{ id: '9' }]);
		expect(feed.nextCursor).toBe('c9');
	});
});
