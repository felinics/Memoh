import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef, useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { BorderlessFields } from './field-surface';
import { SearchInput } from './SearchInput';
import { UiLabelsProvider } from './ui-labels';

describe('SearchInput', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('renders a search input with safe defaults, hidden webkit cancel chrome, ref forwarding, and UiLabels fallback', () => {
    const ref = createRef<HTMLInputElement>();

    render(
      <UiLabelsProvider labels={{ searchPlaceholder: 'Find anything', clear: 'Reset filter' }}>
        <SearchInput ref={ref} defaultValue="hello" aria-label="Filter items" />
      </UiLabelsProvider>,
    );

    const input = screen.getByRole('searchbox', { name: 'Filter items' });
    expect(ref.current).toBe(input);
    expect(input.getAttribute('type')).toBe('search');
    expect(input.getAttribute('enterkeyhint')).toBe('search');
    expect(input.getAttribute('autocapitalize')).toBe('off');
    expect(input.getAttribute('autocomplete')).toBe('off');
    expect(input.getAttribute('placeholder')).toBe('Find anything');
    expect(input.className).toContain('[&::-webkit-search-cancel-button]:hidden');
    expect(screen.getByRole('button', { name: 'Reset filter' })).toBeTruthy();
  });

  it('shows shortcutHint while empty, swaps to clear button when non-empty, and clears + refocuses input on click', async () => {
    const user = userEvent.setup();
    const onClear = vi.fn<() => void>();

    function ControlledSearch() {
      const [query, setQuery] = useState('');
      return (
        <SearchInput
          value={query}
          onValueChange={setQuery}
          onClear={onClear}
          placeholder="Search settings"
          clearLabel="Clear search"
          aria-label="Search settings"
          shortcutHint={<kbd data-testid="shortcut-hint">/</kbd>}
        />
      );
    }

    render(<ControlledSearch />);

    const input = screen.getByRole<HTMLInputElement>('searchbox', { name: 'Search settings' });
    expect(screen.getByTestId('shortcut-hint').textContent).toBe('/');
    expect(screen.queryByRole('button', { name: 'Clear search' })).toBeNull();

    await user.type(input, 'password');
    expect(input.value).toBe('password');
    expect(screen.queryByTestId('shortcut-hint')).toBeNull();

    const clearBtn = screen.getByRole('button', { name: 'Clear search' });
    await user.click(clearBtn);

    expect(onClear).toHaveBeenCalledTimes(1);
    expect(input.value).toBe('');
    expect(document.activeElement).toBe(input);
    expect(screen.getByTestId('shortcut-hint')).toBeTruthy();
  });

  it('applies a borderless pill field surface by default without an outer BorderlessFields provider and hides clear when disabled or readOnly', () => {
    const { container } = render(
      <>
        <SearchInput value="locked" onValueChange={() => {}} disabled aria-label="Disabled search" />
        <SearchInput value="readonly" onValueChange={() => {}} readOnly aria-label="Readonly search" />
      </>,
    );

    expect(screen.queryByRole('button', { name: 'Clear' })).toBeNull();
    const shells = container.querySelectorAll('[data-slot="search-input"]');
    expect(shells).toHaveLength(2);
    for (const shell of shells) {
      expect(shell.className).toContain('border-0');
      expect(shell.className).toContain('rounded-full');
      expect(shell.className).toContain('bg-hover-soft');
    }
  });

  it('renders a flat transparent control surface for variant="menu" even inside BorderlessFields', () => {
    const { container } = render(
      <BorderlessFields value={true}>
        <SearchInput variant="menu" aria-label="Menu filter" />
      </BorderlessFields>,
    );

    const shell = container.querySelector('[data-slot="search-input"]');
    expect(shell?.className).toContain('rounded-none');
    expect(shell?.className).toContain('border-0');
    expect(shell?.className).toContain('bg-transparent');
    expect(shell?.className).toContain('px-2.5');
    expect(shell?.className).not.toContain('rounded-full');
    expect(shell?.className).not.toContain('bg-hover-soft');
  });

  it('supports callback refs with cleanup', () => {
    const captured: (HTMLInputElement | null)[] = [];
    const cleanupSpy = vi.fn<() => void>();

    const { unmount } = render(
      <SearchInput
        aria-label="Callback ref search"
        ref={(node) => {
          captured.push(node);
          return cleanupSpy;
        }}
      />,
    );

    expect(captured).toHaveLength(1);
    expect(captured[0]).toBeInstanceOf(HTMLInputElement);

    unmount();
    expect(cleanupSpy).toHaveBeenCalledTimes(1);
  });
});
