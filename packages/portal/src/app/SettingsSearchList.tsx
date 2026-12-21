import type { SiteCapabilities } from '@memoh/api-sdk';
import { GroupedCard, ScrollArea, SearchInput, cn } from '@memoh/ui';
import { ChevronRight } from 'lucide-react';
import {
  Fragment,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
  type Ref,
} from 'react';
import { useMessages } from '#shared/i18n';
import {
  searchSettingsEntries,
  type SettingsSearchEntry,
  type SettingsSearchMatch,
  type TextHighlightRange,
} from './settingsSearch';

export function getSettingsSearchOptionId(listId: string, index: number): string {
  return `${listId}-option-${index}`;
}

function isImeComposing(event: KeyboardEvent<HTMLInputElement>): boolean {
  return event.nativeEvent.isComposing || event.nativeEvent.keyCode === 229 || event.keyCode === 229;
}

function formatBreadcrumb(entry: SettingsSearchEntry): string | null {
  const parts: string[] = [];
  if (entry.sectionLabel) {
    parts.push(entry.sectionLabel);
  }
  if (entry.subLabel && entry.subLabel !== entry.sectionLabel && entry.subLabel !== entry.label) {
    parts.push(entry.subLabel);
  }
  if (parts.length === 0) {
    return null;
  }
  if (parts.length === 1 && parts[0] === entry.label) {
    return null;
  }
  return parts.join(' \u203a ');
}

function renderHighlightedLabel(label: string, ranges: readonly TextHighlightRange[]): ReactNode {
  if (ranges.length === 0) {
    return label;
  }
  const nodes: ReactNode[] = [];
  let cursor = 0;
  for (let i = 0; i < ranges.length; i += 1) {
    const range = ranges[i];
    if (!range) continue;
    const [start, end] = range;
    if (start > cursor) {
      nodes.push(<Fragment key={`t-${i}`}>{label.slice(cursor, start)}</Fragment>);
    }
    if (end > start) {
      nodes.push(
        <mark key={`m-${i}`} className="rounded-[2px] bg-accent/15 font-medium text-ink">
          {label.slice(start, end)}
        </mark>,
      );
    }
    cursor = Math.max(cursor, end);
  }
  if (cursor < label.length) {
    nodes.push(<Fragment key="tail">{label.slice(cursor)}</Fragment>);
  }
  return nodes;
}

export interface SettingsSearchListProps {
  readonly id: string;
  readonly matches: readonly SettingsSearchMatch[];
  readonly activeIndex: number;
  readonly listboxLabel: string;
  readonly emptyMessage: string;
  readonly mobile?: boolean;
  readonly onActiveIndexChange: (index: number, source: 'pointer') => void;
  readonly onSelect: (entry: SettingsSearchEntry) => void;
  readonly className?: string;
}

/**
 * WAI-ARIA listbox renderer for settings search results with highlighted label spans,
 * breadcrumb subtitles, privacy unmasking on static copy, and mouse-only hover tracking.
 */
export function SettingsSearchList({
  id,
  matches,
  activeIndex,
  listboxLabel,
  emptyMessage,
  mobile = false,
  onActiveIndexChange,
  onSelect,
  className,
}: SettingsSearchListProps) {
  if (matches.length === 0) {
    return (
      <div className={className}>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- WAI-ARIA APG combobox requires an aria-controls listbox target while rendering custom empty feedback */}
        <div id={id} role="listbox" aria-label={listboxLabel} className="sr-only" />
        <p data-sentry-unmask="" className="px-3 py-6 text-center text-[13px] text-ink-2">
          {emptyMessage}
        </p>
      </div>
    );
  }

  const options = matches.map((match, index) => {
    const isActive = index === activeIndex;
    const breadcrumb = formatBreadcrumb(match.entry);
    const optionId = getSettingsSearchOptionId(id, index);

    return (
      <div
        key={match.entry.id}
        id={optionId}
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- WAI-ARIA APG combobox options carry rich highlight/breadcrumb markup unsupported by native <option>
        role="option"
        aria-selected={isActive}
        tabIndex={-1}
        onMouseDown={(event) => event.preventDefault()}
        onPointerMove={(event) => {
          if (event.pointerType !== 'mouse') return;
          if (!isActive) {
            onActiveIndexChange(index, 'pointer');
          }
          match.entry.preload?.();
        }}
        onKeyDown={(event) => {
          if (event.key === 'Enter' || event.key === ' ') {
            event.preventDefault();
            onSelect(match.entry);
          }
        }}
        onClick={() => onSelect(match.entry)}
        className={
          mobile
            ? cn(
                'relative flex min-h-[52px] w-full cursor-pointer items-center justify-between gap-3 px-4 py-2.5 text-left outline-none select-none transition-colors',
                isActive ? 'bg-hover-soft text-ink' : 'text-ink active:bg-hover-soft',
              )
            : cn(
                'flex min-h-9 w-full cursor-pointer flex-col justify-center gap-0.5 rounded-item px-2.5 py-1.5 text-left text-[14px] outline-none select-none transition-colors',
                isActive ? 'bg-rail-selected text-ink' : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
              )
        }
      >
        {mobile ? (
          <>
            <span className="flex min-w-0 flex-1 flex-col gap-0.5">
              <span data-sentry-unmask="" className="truncate text-[15px] leading-snug font-normal text-ink">
                {renderHighlightedLabel(match.entry.label, match.matchRanges)}
              </span>
              {breadcrumb && (
                <span data-sentry-unmask="" className="truncate text-[12px] leading-tight text-ink-3">
                  {breadcrumb}
                </span>
              )}
            </span>
            <ChevronRight size={17} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
          </>
        ) : (
          <>
            <span data-sentry-unmask="" className="truncate leading-5 font-normal">
              {renderHighlightedLabel(match.entry.label, match.matchRanges)}
            </span>
            {breadcrumb && (
              <span data-sentry-unmask="" className="truncate text-xs leading-tight text-ink-2">
                {breadcrumb}
              </span>
            )}
          </>
        )}
      </div>
    );
  });

  if (mobile) {
    return (
      <div className={className}>
        <GroupedCard mobile>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- WAI-ARIA APG combobox listbox requires custom rich option markup unsupported by native <select>/<datalist> */}
          <div id={id} role="listbox" aria-label={listboxLabel} className="divide-y divide-line">
            {options}
          </div>
        </GroupedCard>
      </div>
    );
  }

  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- WAI-ARIA APG combobox listbox requires custom rich option markup unsupported by native <select>/<datalist>
    <div id={id} role="listbox" aria-label={listboxLabel} className={cn('flex flex-col gap-0.5', className)}>
      {options}
    </div>
  );
}

export interface SettingsSearchComboboxProps {
  readonly entries: readonly SettingsSearchEntry[];
  readonly query: string;
  readonly onQueryChange: (query: string) => void;
  readonly onSelect: (entry: SettingsSearchEntry) => void;
  readonly capabilities?: SiteCapabilities;
  readonly currentRole?: string;
  readonly mobile?: boolean;
  readonly ref?: Ref<HTMLInputElement>;
  readonly onInputFocusChange?: (focused: boolean) => void;
  readonly shortcutHint?: ReactNode;
  readonly className?: string;
  readonly resultsClassName?: string;
  /** Content rendered in place of search results when query is empty or whitespace-only. */
  readonly idleContent?: ReactNode;
}

/**
 * WAI-ARIA APG combobox for SettingsOverlay combining SearchInput, live-region count announcements,
 * IME-safe keyboard navigation (ArrowDown/Up, Home/End, Enter, Escape), and SettingsSearchList.
 */
export function SettingsSearchCombobox({
  entries,
  query,
  onQueryChange,
  onSelect,
  capabilities,
  currentRole,
  mobile = false,
  ref,
  onInputFocusChange,
  shortcutHint,
  className,
  resultsClassName,
  idleContent,
}: SettingsSearchComboboxProps) {
  const m = useMessages();
  const listId = useId();
  const localInputRef = useRef<HTMLInputElement | null>(null);
  const selectionSourceRef = useRef<'keyboard' | 'pointer' | 'reset'>('reset');
  const [activeState, setActiveState] = useState<{ readonly query: string; readonly index: number }>({
    query: '',
    index: 0,
  });

  const isSearching = query.trim().length > 0;
  const matches = useMemo(
    () => (isSearching ? searchSettingsEntries(entries, query, { capabilities, currentRole, isMobile: mobile }) : []),
    [capabilities, currentRole, entries, isSearching, mobile, query],
  );

  const rawIndex = activeState.query === query ? activeState.index : 0;
  const activeIndex = matches.length === 0 ? -1 : Math.min(Math.max(rawIndex, 0), matches.length - 1);
  const activeOptionId = isSearching && activeIndex >= 0 ? getSettingsSearchOptionId(listId, activeIndex) : undefined;

  useEffect(() => {
    if (!isSearching || activeIndex < 0 || selectionSourceRef.current !== 'keyboard') {
      return;
    }
    const optionEl = document.getElementById(getSettingsSearchOptionId(listId, activeIndex));
    optionEl?.scrollIntoView?.({ block: 'nearest' });
  }, [activeIndex, isSearching, listId]);

  function setCombinedInputRef(node: HTMLInputElement | null) {
    localInputRef.current = node;
    if (typeof ref === 'function') {
      const cleanup = ref(node);
      if (typeof cleanup === 'function') {
        return () => {
          localInputRef.current = null;
          cleanup();
        };
      }
      return undefined;
    }
    if (ref) {
      ref.current = node;
    }
    return undefined;
  }

  function handleSelectMatch(entry: SettingsSearchEntry) {
    onSelect(entry);
    if (!mobile) {
      selectionSourceRef.current = 'reset';
      onQueryChange('');
      localInputRef.current?.blur();
    }
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (isImeComposing(event)) {
      return;
    }

    if (event.key === 'Escape') {
      if (query.length > 0) {
        event.preventDefault();
        event.stopPropagation();
        event.nativeEvent.stopPropagation();
        selectionSourceRef.current = 'reset';
        onQueryChange('');
      }
      return;
    }

    if (!isSearching || matches.length === 0) {
      return;
    }

    if (event.key === 'ArrowDown') {
      event.preventDefault();
      const nextIndex = activeIndex < 0 ? 0 : (activeIndex + 1) % matches.length;
      selectionSourceRef.current = 'keyboard';
      setActiveState({ query, index: nextIndex });
      matches[nextIndex]?.entry.preload?.();
      return;
    }

    if (event.key === 'ArrowUp') {
      event.preventDefault();
      const nextIndex = activeIndex <= 0 ? matches.length - 1 : activeIndex - 1;
      selectionSourceRef.current = 'keyboard';
      setActiveState({ query, index: nextIndex });
      matches[nextIndex]?.entry.preload?.();
      return;
    }

    if (event.key === 'Home') {
      event.preventDefault();
      selectionSourceRef.current = 'keyboard';
      setActiveState({ query, index: 0 });
      matches[0]?.entry.preload?.();
      return;
    }

    if (event.key === 'End') {
      event.preventDefault();
      const lastIndex = matches.length - 1;
      selectionSourceRef.current = 'keyboard';
      setActiveState({ query, index: lastIndex });
      matches[lastIndex]?.entry.preload?.();
      return;
    }

    if (event.key === 'Enter' && activeIndex >= 0) {
      const selected = matches[activeIndex];
      if (!selected) return;
      event.preventDefault();
      handleSelectMatch(selected.entry);
    }
  }

  const placeholder = m.settings_searchPlaceholder();
  const clearLabel = m.settings_searchClear();
  const emptyMessage = m.settings_searchEmpty();
  const liveAnnouncement = !isSearching
    ? ''
    : matches.length === 0
      ? emptyMessage
      : matches.length === 1
        ? m.settings_searchResultsCountOne()
        : m.settings_searchResultsCount({ count: String(matches.length) });

  const control = (
    <SearchInput
      ref={setCombinedInputRef}
      value={query}
      onValueChange={(nextValue) => {
        selectionSourceRef.current = 'reset';
        onQueryChange(nextValue);
      }}
      onFocus={() => onInputFocusChange?.(true)}
      onBlur={() => onInputFocusChange?.(false)}
      onKeyDown={handleKeyDown}
      size="md"
      shape="auto"
      className="md:gap-[11px] md:rounded-item md:px-[11px] md:text-[14px]"
      placeholder={placeholder}
      clearLabel={clearLabel}
      shortcutHint={shortcutHint}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- SearchInput forwards role="combobox" directly onto its underlying <input> element
      role="combobox"
      aria-label={placeholder}
      aria-autocomplete="list"
      aria-expanded={isSearching}
      aria-controls={isSearching ? listId : undefined}
      aria-activedescendant={activeOptionId}
    />
  );

  const liveRegion = (
    <output aria-live="polite" aria-atomic="true" className="sr-only">
      {liveAnnouncement}
    </output>
  );

  const resultsList = (
    <SettingsSearchList
      id={listId}
      matches={matches}
      activeIndex={activeIndex}
      listboxLabel={placeholder}
      emptyMessage={emptyMessage}
      mobile={mobile}
      className={resultsClassName}
      onActiveIndexChange={(nextIndex) => {
        selectionSourceRef.current = 'pointer';
        setActiveState({ query, index: nextIndex });
      }}
      onSelect={handleSelectMatch}
    />
  );

  if (mobile) {
    return (
      <div className={className}>
        <div className="shrink-0">{control}</div>
        {liveRegion}
        {isSearching ? resultsList : idleContent}
      </div>
    );
  }

  return (
    <div
      className={cn(
        'flex h-full min-h-0 flex-col gap-2.5 pt-[var(--nav-inset)] [--nav-inset:calc(var(--radius-modal)-var(--radius-item)-1px)]',
        className,
      )}
    >
      <div className="shrink-0 px-[var(--nav-inset)]">{control}</div>
      {liveRegion}
      <ScrollArea
        key={isSearching ? 'results' : 'sections'}
        className="min-h-0 flex-1"
        viewportClassName="px-[var(--nav-inset)] pb-[var(--nav-inset)]"
        contentClassName="flex flex-col"
      >
        {isSearching ? resultsList : idleContent}
      </ScrollArea>
    </div>
  );
}
