import formats from '$lib/media-formats.json';

const videoExtensions = new Set(
	formats.filter((format) => format.kind === 'video').flatMap((format) => format.extensions)
);

export function isFormatVideo(format: string): boolean {
	return videoExtensions.has(format.toLowerCase());
}

export function mediaBorderClass(format: string): string {
	return isFormatVideo(format) ? 'border-2 border-dashed border-neutral-900' : '';
}
