import { describe, expect, it } from 'vitest';
import { distributeByHeight } from './masonryDistribution';

describe('masonry distribution', () => {
	it('uses displayed aspect ratios to choose the shortest column', () => {
		const wide = { width: 200, height: 100 };
		const tall = { width: 50, height: 100 };
		const square = { width: 100, height: 100 };

		expect(distributeByHeight([wide, tall, square], 2)).toEqual([[wide, square], [tall]]);
	});

	it('keeps already-loaded items in their columns when another page is appended', () => {
		const firstPage = [
			{ width: 200, height: 100 },
			{ width: 50, height: 100 },
			{ width: 100, height: 100 }
		];
		const previous = distributeByHeight(firstPage, 2);
		const next = distributeByHeight([...firstPage, { width: 200, height: 100 }], 2);

		expect(next.map((column, index) => column.slice(0, previous[index].length))).toEqual(previous);
	});
});
