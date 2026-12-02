import formats from '#lib/media-formats.json';
import type { MediaItem, MediaPreviewItem } from '#lib/types/media.ts';

const videoExtensions = new Set(
	formats.filter((format) => format.kind === 'video').flatMap((format) => format.extensions)
);

export function isFormatVideo(format: string): boolean {
	return videoExtensions.has(format.toLowerCase());
}

export function mediaBorderClass(format: string): string {
	return isFormatVideo(format) ? 'border-2 border-dashed border-neutral-900' : '';
}
export function toMediaPreview(item: MediaItem): MediaPreviewItem {
	const hasDimensions = item.width > 0 && item.height > 0;
	const displayHeight = hasDimensions ? Math.min(item.height, item.width * 3) : item.height;
	return {
		...item,
		height: displayHeight,
		displayHeight,
		originalHeight: item.height,
		cropped: hasDimensions && displayHeight < item.height
	};
}
