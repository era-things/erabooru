import { PAGE_SIZE } from '../constants';

export interface SearchParamsOptions {
	pageSize: number;
	query?: string;
	vectorQuery?: string | null | undefined;
	cursor?: string | null | undefined;
	seed?: string | null;
}

export function parseSearchParams(params: URLSearchParams) {
	const rawQuery = (params.get('q') ?? '').trim();
	const vectorFlag = params.get('vector') === '1';
	const vectorText = (params.get('vector_q') ?? '').trim();
	const random = params.get('sort') === 'random';
	const legacyVector = !random && vectorFlag && !vectorText;
	const rawSize = params.get('page_size') ?? '';
	const size = /^[+-]?\d+$/.test(rawSize) ? Number(rawSize) : 0;
	return {
		query: legacyVector && !params.has('vector_q') ? '' : rawQuery,
		vectorQuery: random ? ':random' : legacyVector ? rawQuery : vectorText,
		seed: params.get('seed') ?? '',
		pageSize: Number.isSafeInteger(size) && size > 0 ? Math.min(size, PAGE_SIZE) : PAGE_SIZE
	};
}

export function createRandomSeed(): string {
	return Array.from({ length: 5 }, () =>
		String.fromCharCode(97 + Math.floor(Math.random() * 26))
	).join('');
}

export function buildSearchParams({
	pageSize,
	query,
	vectorQuery,
	cursor,
	seed
}: SearchParamsOptions): URLSearchParams {
	const params = new URLSearchParams({
		page_size: String(pageSize)
	});

	if (query) {
		params.set('q', query);
	}

	const vectorText = typeof vectorQuery === 'string' ? vectorQuery.trim() : '';
	if (vectorText === ':random') {
		params.set('sort', 'random');
		if (seed) params.set('seed', seed);
	} else if (vectorText) {
		params.set('vector_q', vectorText);
	}
	if (cursor) params.set('cursor', cursor);

	return params;
}

export function buildSearchUrl(options: SearchParamsOptions): string {
	return `/?${buildSearchParams(options).toString()}`;
}
