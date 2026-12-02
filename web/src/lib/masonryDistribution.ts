export function distributeByHeight<T extends { width: number; height: number }>(
	items: readonly T[],
	columnCount: number
): T[][] {
	const columns: T[][] = Array.from({ length: columnCount }, () => []);
	const heights = columns.map(() => 0);

	for (const item of items) {
		let shortest = 0;
		for (let column = 1; column < columns.length; column++) {
			if (heights[column] < heights[shortest]) shortest = column;
		}
		columns[shortest].push(item);
		// Equal-width columns let us compare displayed heights in units of column width.
		heights[shortest] += item.width > 0 && item.height > 0 ? item.height / item.width : 1;
	}
	return columns;
}
