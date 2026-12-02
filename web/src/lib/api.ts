import type { MediaItem, MediaDetail, ProcessingStatus, TagCount } from './types/media';
import { buildSearchParams } from './utils/searchParams';

const apiBase = '/api';
export const MEDIA_BATCH_SIZE = 100;

export interface MediaPreviewsResponse {
	media: MediaItem[];
	next_cursor: string;
}

export interface HiddenTagFilter {
	id: number;
	value: string;
	is_default: boolean;
}

export interface HiddenTagFiltersResponse {
	filters: HiddenTagFilter[];
	active: {
		id: number | null;
		value: string;
	};
}

export class ApiError extends Error {
	constructor(
		public status: number,
		message: string
	) {
		super(message);
	}
}

interface RequestOptions extends RequestInit {
	errorMessage?: (status: number, body: { error?: string } | null) => string;
	ignoreStatuses?: number[];
}

async function parseErrorBody(res: Response): Promise<{ error?: string } | null> {
	return res
		.json()
		.then((data) => (data && typeof data === 'object' ? (data as { error?: string }) : null))
		.catch(() => null);
}

async function requestResponse(path: string, options: RequestOptions = {}): Promise<Response> {
	const { errorMessage, ignoreStatuses, ...init } = options;
	const res = await fetch(`${apiBase}${path}`, init);
	if (!res.ok && !ignoreStatuses?.includes(res.status)) {
		const body = await parseErrorBody(res);
		const message =
			errorMessage?.(res.status, body) ?? body?.error ?? `HTTP ${res.status} ${res.statusText}`;
		throw new ApiError(res.status, message);
	}
	return res;
}

async function requestJson<T>(path: string, options?: RequestOptions): Promise<T> {
	const res = await requestResponse(path, options);
	return res.json() as Promise<T>;
}

async function requestVoid(path: string, options?: RequestOptions): Promise<void> {
	await requestResponse(path, options);
}

function jsonPost(body: unknown, signal?: AbortSignal): RequestInit {
	return {
		method: 'POST',
		headers: { 'Content-Type': 'application/json' },
		body: JSON.stringify(body),
		signal
	};
}

export function fetchMediaPreviews(
	query: string,
	pageSize: number,
	vectorQuery?: string | null,
	cursor?: string | null,
	signal?: AbortSignal,
	seed?: string | null
): Promise<MediaPreviewsResponse> {
	const params = buildSearchParams({ pageSize, query, vectorQuery, cursor, seed });
	return requestJson(`/media/previews?${params.toString()}`, { signal });
}

export function fetchMediaDetail(id: string, signal?: AbortSignal): Promise<MediaDetail> {
	return requestJson(`/media/${id}`, { signal });
}

export function deleteMedia(id: string): Promise<void> {
	return requestVoid(`/media/${id}`, { method: 'DELETE' });
}

export function updateMediaTags(id: string, tags: string[]): Promise<void> {
	return requestVoid(`/media/${id}/tags`, jsonPost({ tags }));
}

export interface TagRecommendationsResponse {
	recommended: { name: string; score: number; examples: number; muted?: boolean }[];
	low_evidence: { name: string; score: number; examples: number }[];
	negative: string[];
	embedding_ready: boolean;
}

export type TagFeedbackAction = 'accept' | 'reject' | 'clear';

interface TagFeedbackResult {
	id: string;
	found: boolean;
	tag_added: boolean;
	tag_removed: boolean;
}

export function fetchTagRecommendations(
	id: string,
	signal?: AbortSignal
): Promise<TagRecommendationsResponse> {
	return requestJson(`/media/${id}/tag-recommendations`, { signal });
}

export function sendTagFeedback(id: string, tag: string, action: TagFeedbackAction): Promise<void> {
	return requestVoid(`/media/${id}/tag-feedback`, {
		...jsonPost({ tag, action }),
		errorMessage: (status) => `Could not save tag feedback (HTTP ${status})`
	});
}

export async function sendTagFeedbackBatch(
	ids: string[],
	tag: string,
	action: TagFeedbackAction
): Promise<TagFeedbackResult[]> {
	const data = await requestJson<{ results: TagFeedbackResult[] }>(
		'/tags/feedback',
		jsonPost({ ids, tag, action })
	);
	return data.results;
}

export interface TagStatisticsStatus {
	state: string;
	rebuilt_at: string | null;
	legacy_embeddings: number;
	active_profile: string;
	tags: number;
}

export function fetchTagStatisticsStatus(signal?: AbortSignal): Promise<TagStatisticsStatus> {
	return requestJson('/settings/tag-statistics', { signal });
}

export function rebuildTagStatistics(legacyProfile = '', signal?: AbortSignal): Promise<void> {
	const query = legacyProfile ? `?legacy_profile=${encodeURIComponent(legacyProfile)}` : '';
	return requestVoid(`/settings/tag-statistics/rebuild${query}`, {
		method: 'POST',
		signal,
		errorMessage: (status) => `Could not start rebuild (HTTP ${status})`
	});
}

export function uploadMedia(file: File): Promise<{ id: string; existed: boolean }> {
	const body = new FormData();
	body.append('file', file, file.name);
	return requestJson('/media', { method: 'POST', body });
}

interface MediaIngestion extends MediaItem {
	status: ProcessingStatus;
}

export async function fetchMediaIngestion(
	ids: string[],
	signal: AbortSignal
): Promise<MediaIngestion[]> {
	const params = new URLSearchParams();
	for (const id of ids) params.append('id', id);
	const data = await requestJson<{ media: MediaIngestion[] }>(`/media/ingestion?${params}`, {
		signal
	});
	return data.media;
}

export interface RepairScan {
	job_id: number;
	state:
		| 'available'
		| 'pending'
		| 'running'
		| 'retryable'
		| 'scheduled'
		| 'completed'
		| 'cancelled'
		| 'discarded';
	result?: { processing_jobs: number; embedding_jobs: number; cleanup_jobs: number } | null;
}

export function startMediaRepair(signal: AbortSignal): Promise<RepairScan> {
	return requestJson('/admin/regenerate', { method: 'POST', signal });
}

export function fetchMediaRepair(id: number, signal: AbortSignal): Promise<RepairScan> {
	return requestJson(`/admin/regenerate/${id}`, { signal });
}

export const metadataExportURL = `${apiBase}/admin/export-tags`;

export async function importMediaTags(file: File): Promise<number> {
	const res = await fetch(`${apiBase}/admin/import-tags`, {
		method: 'POST',
		headers: {
			'Content-Type': 'application/x-ndjson',
			'Content-Encoding': 'gzip'
		},
		body: file
	});
	const payload = (await parseErrorBody(res)) as {
		error?: string;
		records_restored?: number;
	} | null;
	if (!res.ok) {
		if (payload && typeof payload.records_restored === 'number') {
			throw new ApiError(
				res.status,
				`${payload.error ?? res.statusText}. Records restored before the error: ${payload.records_restored}.`
			);
		}
		throw new ApiError(res.status, payload?.error ?? `HTTP ${res.status} ${res.statusText}`);
	}
	if (!payload || typeof payload.records_restored !== 'number') {
		throw new ApiError(res.status, 'Invalid import response from server.');
	}
	return payload.records_restored;
}

export async function fetchTags(signal?: AbortSignal): Promise<TagCount[]> {
	const data = await requestJson<{ tags: TagCount[] }>('/tags', { signal });
	return data.tags;
}

export interface TagReviewResponse extends MediaPreviewsResponse {
	representatives: MediaItem[];
}

export function fetchTagReview(
	tag: string,
	cursor = '',
	signal?: AbortSignal
): Promise<TagReviewResponse> {
	const params = new URLSearchParams({ tag, cursor });
	return requestJson(`/tags/review?${params}`, { signal });
}

export async function fetchTagSuggestions(
	prefix: string,
	signal?: AbortSignal
): Promise<TagCount[]> {
	const params = new URLSearchParams({ q: prefix });
	const data = await requestJson<{ tags: TagCount[] }>(`/tags/suggest?${params.toString()}`, {
		signal
	});
	return data.tags;
}

export function fetchHiddenTagFilters(signal?: AbortSignal): Promise<HiddenTagFiltersResponse> {
	return requestJson('/settings/hidden-tags', { signal });
}

export function createHiddenTagFilter(value: string): Promise<void> {
	return requestVoid('/settings/hidden-tags', jsonPost({ value }));
}

export function selectHiddenTagFilter(id: number): Promise<void> {
	return requestVoid(`/settings/hidden-tags/${id}/select`, {
		method: 'POST',
		errorMessage: (status) => `HTTP ${status}`
	});
}

export function deleteHiddenTagFilter(id: number): Promise<void> {
	return requestVoid(`/settings/hidden-tags/${id}`, {
		method: 'DELETE',
		ignoreStatuses: [404]
	});
}
