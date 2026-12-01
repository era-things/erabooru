import formats from '$lib/media-formats.json';
import type { MediaItem, MediaPreviewItem } from '$lib/types/media';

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
	const displayHeight = Math.min(item.height, item.width * 3);
	return {
		...item,
		height: displayHeight,
		displayHeight,
		originalHeight: item.height,
		cropped: displayHeight < item.height
	};
}
