import { describe, expect, it } from 'vitest';
import { buildSearchParams, buildSearchUrl, parseSearchParams } from './searchParams';

describe('search sorting parameters', () => {
	it('sends random sorting and its saved seed without enabling vector inference', () => {
		const params = buildSearchParams({
			pageSize: 60,
			query: 'cat',
			vectorQuery: ' :random ',
			seed: 'saved',
			cursor: 'next'
		});
		expect(Object.fromEntries(params)).toEqual({
			page_size: '60',
			q: 'cat',
			sort: 'random',
			seed: 'saved',
			cursor: 'next'
		});
	});
	it('preserves a supplied seed in shareable URLs', () => {
		const url = new URL(
			buildSearchUrl({ pageSize: 60, vectorQuery: ':random', seed: 'abcde' }),
			'http://localhost'
		);
		expect(url.searchParams.get('seed')).toBe('abcde');
		expect(url.searchParams.get('sort')).toBe('random');
	});
	it('keeps ordinary similarity sorting compatible and drops random-only parameters', () => {
		const params = buildSearchParams({
			pageSize: 60,
			query: 'cat',
			vectorQuery: 'forest',
			seed: 'old-seed'
		});
		expect(Object.fromEntries(params)).toEqual({
			page_size: '60',
			q: 'cat',
			vector_q: 'forest'
		});
	});
	it.each([
		['q=tag&vector=1', '', 'tag'],
		['q=tag&vector=1&vector_q=', 'tag', 'tag'],
		['q=tag&vector=1&vector_q=++', 'tag', 'tag'],
		['q=tag&vector_q=forest', 'tag', 'forest'],
		['q=tag&vector_q=++', 'tag', '']
	])('parses %s with the same tag and vector queries as the API', (url, query, vectorQuery) => {
		expect(parseSearchParams(new URLSearchParams(url))).toMatchObject({ query, vectorQuery });
	});
	it('keeps the random seed when building the next page from a shareable URL', () => {
		const search = parseSearchParams(
			new URLSearchParams('q=tag&vector=1&vector_q=forest&sort=random&seed=saved&page_size=40')
		);
		expect(Object.fromEntries(buildSearchParams({ ...search, cursor: 'next' }))).toEqual({
			page_size: '40',
			q: 'tag',
			sort: 'random',
			seed: 'saved',
			cursor: 'next'
		});
	});
});
