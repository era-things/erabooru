<script lang="ts">
	import { fetchTagSuggestions } from '#lib/api.ts';
	import type { TagCount } from '#lib/types/media.ts';
	import { createRequest } from '#lib/utils/request.svelte.ts';

	let {
		value = $bindable(''),
		placeholder = '',
		disabled = false,
		inputClass = 'rounded border px-2 py-1',
		containerClass = '',
		id,
		name,
		autofocus = false,
		oncommit
	}: {
		value: string;
		placeholder?: string;
		disabled?: boolean;
		inputClass?: string;
		containerClass?: string;
		id?: string;
		name?: string;
		autofocus?: boolean;
		oncommit?: (event: { value: string; nativeEvent: KeyboardEvent }) => void;
	} = $props();

	const fallbackId = $props.id();
	const resolvedId = $derived(id ?? fallbackId);

	let inputRef: HTMLInputElement | null = $state(null);
	const request = createRequest<TagCount[]>();
	const suggestions = $derived(request.error ? [] : (request.current ?? []));
	let highlighted = $state(-1);
	let lastTerm = '';
	let contextValue = '';
	let tokenStart = 0;
	let tokenEnd = 0;
	let hasMinusPrefix = false;
	function clearSuggestions() {
		request.cancel();
		highlighted = -1;
		lastTerm = '';
	}

	function parseToken(text: string, cursor: number) {
		const clampedCursor = Math.max(0, Math.min(cursor, text.length));
		const beforeCursor = text.slice(0, clampedCursor);
		const start = (() => {
			const idx = beforeCursor.lastIndexOf(' ');
			return idx === -1 ? 0 : idx + 1;
		})();
		const afterCursorIndex = text.indexOf(' ', clampedCursor);
		const end = afterCursorIndex === -1 ? text.length : afterCursorIndex;
		const hasMinus = text.slice(start, start + 1) === '-';
		const typedBeforeCursor = hasMinus
			? text.slice(start + 1, clampedCursor)
			: text.slice(start, clampedCursor);
		return { start, end, hasMinus, typedBeforeCursor };
	}

	function updateContext(event: Event) {
		if (disabled || (event instanceof InputEvent && event.isComposing)) return;
		const input = event.currentTarget as HTMLInputElement;
		const text = input.value;
		contextValue = text;
		const { start, end, hasMinus, typedBeforeCursor } = parseToken(
			text,
			input.selectionStart ?? text.length
		);
		tokenStart = start;
		tokenEnd = end;
		hasMinusPrefix = hasMinus;
		const term = typedBeforeCursor.trim();
		if (term === lastTerm && !request.error) return;
		if (!term) {
			clearSuggestions();
			return;
		}
		lastTerm = term;
		highlighted = -1;
		void request.run(
			(signal) => fetchTagSuggestions(term, signal),
			(results) => (highlighted = results.length > 0 ? 0 : -1),
			{ preserveCurrent: true }
		);
	}

	function applySuggestion(suggestion: TagCount) {
		if (!inputRef) return;
		const prefix = value.slice(0, tokenStart);
		const suffix = value.slice(tokenEnd);
		const replacement = `${hasMinusPrefix ? '-' : ''}${suggestion.name}`;
		contextValue = `${prefix}${replacement}${suffix}`;
		value = contextValue;
		const newCursor = prefix.length + replacement.length;
		requestAnimationFrame(() => {
			if (inputRef && document.activeElement === inputRef) {
				inputRef.setSelectionRange(newCursor, newCursor);
			}
		});
		clearSuggestions();
	}

	function handleKeyup(event: KeyboardEvent) {
		if (event.isComposing || event.keyCode === 229) return;
		if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) updateContext(event);
	}

	function moveHighlight(delta: number) {
		if (!suggestions.length) return;
		const count = suggestions.length;
		highlighted = (((highlighted + delta) % count) + count) % count;
	}

	function handleKeydown(event: KeyboardEvent) {
		if (event.isComposing || event.keyCode === 229) return;
		if (event.key === 'Tab' && suggestions.length) {
			event.preventDefault();
			moveHighlight(event.shiftKey ? -1 : 1);
			return;
		}
		if (event.key === 'ArrowDown' && suggestions.length) {
			event.preventDefault();
			moveHighlight(1);
			return;
		}
		if (event.key === 'ArrowUp' && suggestions.length) {
			event.preventDefault();
			moveHighlight(-1);
			return;
		}
		if (event.key === 'Enter') {
			// First priority: apply suggestion if one is highlighted
			if (suggestions.length && highlighted >= 0) {
				event.preventDefault();
				applySuggestion(suggestions[highlighted]);
				return;
			}
			// Second priority: trigger commit callback if provided
			if (oncommit) {
				event.preventDefault();
				oncommit({ value, nativeEvent: event });
			}
			// Don't prevent default if no commit handler - let form submit naturally
			return;
		}
		if (event.key === 'Escape' && (suggestions.length || request.loading)) {
			event.preventDefault();
			clearSuggestions();
		}
	}

	$effect(() => {
		if (disabled || value !== contextValue) {
			contextValue = value;
			clearSuggestions();
		}
	});
</script>

<div class={`relative ${containerClass}`}>
	<input
		bind:this={inputRef}
		bind:value
		{placeholder}
		{disabled}
		id={resolvedId}
		{name}
		class={inputClass}
		autocomplete="off"
		autocapitalize="none"
		spellcheck={false}
		aria-autocomplete="list"
		aria-expanded={suggestions.length > 0}
		aria-activedescendant={highlighted >= 0 ? `${resolvedId}-option-${highlighted}` : undefined}
		oninput={updateContext}
		onfocus={updateContext}
		onclick={updateContext}
		onblur={clearSuggestions}
		onkeydown={handleKeydown}
		onkeyup={handleKeyup}
		{...autofocus ? { autofocus: true } : {}}
	/>
	{#if suggestions.length}
		<ul
			class="absolute right-0 left-0 z-20 mt-1 max-h-56 overflow-auto rounded border border-gray-200 bg-white text-sm shadow-lg"
			role="listbox"
		>
			{#each suggestions as suggestion, index (suggestion.name)}
				<li
					id={`${resolvedId}-option-${index}`}
					role="option"
					aria-selected={index === highlighted}
					class={`flex cursor-pointer items-center justify-between gap-3 px-3 py-1 ${
						index === highlighted ? 'bg-blue-50 text-blue-900' : ''
					}`}
					onmousedown={(e) => {
						e.preventDefault();
						applySuggestion(suggestion);
					}}
					onmousemove={() => (highlighted = index)}
				>
					<span class="truncate">{suggestion.name}</span>
					<span class="text-xs text-gray-500">{suggestion.count.toLocaleString()}</span>
				</li>
			{/each}
		</ul>
	{/if}
</div>
