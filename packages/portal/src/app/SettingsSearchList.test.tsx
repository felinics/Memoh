import { ModalShell, UiLabelsProvider } from '@memoh/ui';
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { CircleUserRound } from 'lucide-react';
import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { SettingsOverlay, type SettingsNavGroup } from './SettingsOverlay';
import { SettingsSearchCombobox } from './SettingsSearchList';
import type { SettingsSearchEntry } from './settingsSearch';

function buildFixtureEntries(spies?: {
  readonly preloadPassword?: () => void;
  readonly preloadMfa?: () => void;
  readonly preloadTheme?: () => void;
}): readonly SettingsSearchEntry[] {
  return [
    {
      id: 'account.password',
      sectionId: 'account',
      label: 'Local password',
      sectionLabel: 'Account',
      subLabel: 'Security',
      keywords: ['password', 'pwd'],
      destination: {
        kind: 'settings',
        section: 'account',
        query: { focus: 'account.security.password' },
      },
      preload: spies?.preloadPassword,
    },
    {
      id: 'account.mfa',
      sectionId: 'account',
      label: 'Multi-factor authentication',
      sectionLabel: 'Account',
      subLabel: 'Security',
      keywords: ['2fa', 'mfa', 'password backup'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.security.mfa' } },
      preload: spies?.preloadMfa,
    },
    {
      id: 'account.passkeys',
      sectionId: 'account',
      label: 'Passkeys',
      sectionLabel: 'Account',
      subLabel: 'Security',
      keywords: ['passkey', 'passwordless'],
      destination: {
        kind: 'settings',
        section: 'account',
        query: { focus: 'account.security.passkeys' },
      },
    },
    {
      id: 'appearance.theme',
      sectionId: 'appearance',
      label: 'Color mode',
      sectionLabel: 'Appearance',
      keywords: ['theme', 'dark'],
      destination: { kind: 'settings', section: 'appearance', query: { focus: 'appearance.theme' } },
      preload: spies?.preloadTheme,
    },
    {
      id: 'about.overview',
      sectionId: 'about',
      label: 'About',
      sectionLabel: 'About',
      keywords: ['about'],
      destination: { kind: 'settings', section: 'about' },
    },
  ];
}

function ComboboxHarness({
  entries,
  mobile = false,
  onSelect,
}: {
  readonly entries: readonly SettingsSearchEntry[];
  readonly mobile?: boolean;
  readonly onSelect: (entry: SettingsSearchEntry) => void;
}) {
  const [query, setQuery] = useState('');
  return (
    <UiLabelsProvider labels={{ close: 'Close', back: 'Back', clear: 'Clear', searchPlaceholder: 'Search' }}>
      <SettingsSearchCombobox
        entries={entries}
        query={query}
        onQueryChange={setQuery}
        onSelect={onSelect}
        mobile={mobile}
        idleContent={<div data-testid="idle-nav">Navigation list</div>}
      />
    </UiLabelsProvider>
  );
}

describe('SettingsSearchCombobox and SettingsSearchList', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('exposes WAI-ARIA APG combobox semantics, treats whitespace-only queries as idle, highlights matches, and unmasks static text without unmasking the input', async () => {
    const user = userEvent.setup();
    const onSelect = vi.fn<(entry: SettingsSearchEntry) => void>();

    render(<ComboboxHarness entries={buildFixtureEntries()} onSelect={onSelect} />);

    const input = screen.getByRole('combobox', { name: 'Search settings' });
    const liveRegion = screen.getByRole('status');
    expect(input.getAttribute('aria-autocomplete')).toBe('list');
    expect(input.getAttribute('aria-expanded')).toBe('false');
    expect(input.getAttribute('aria-controls')).toBeNull();
    expect(input.getAttribute('aria-activedescendant')).toBeNull();
    expect(input.hasAttribute('data-sentry-unmask')).toBe(false);
    expect(screen.getByTestId('idle-nav')).toBeTruthy();
    expect(liveRegion.textContent).toBe('');

    // Whitespace-only query keeps combobox collapsed and idle nav visible.
    await user.type(input, '   ');
    expect(input.getAttribute('aria-expanded')).toBe('false');
    expect(input.getAttribute('aria-controls')).toBeNull();
    expect(screen.getByTestId('idle-nav')).toBeTruthy();
    expect(liveRegion.textContent).toBe('');

    // Clear and type a matching query.
    await user.clear(input);
    await user.type(input, 'pass');

    expect(input.getAttribute('aria-expanded')).toBe('true');
    const listId = input.getAttribute('aria-controls');
    expect(listId).toBeTruthy();
    const listbox = screen.getByRole('listbox');
    expect(listbox.id).toBe(listId);

    const options = within(listbox).getAllByRole('option');
    expect(options).toHaveLength(3);
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');
    expect(options[0]?.getAttribute('tabindex')).toBe('-1');
    expect(input.getAttribute('aria-activedescendant')).toBe(options[0]?.id);
    expect(liveRegion.getAttribute('aria-live')).toBe('polite');
    expect(liveRegion.getAttribute('aria-atomic')).toBe('true');
    expect(liveRegion.textContent).toBe('3 matching settings');

    // Highlight mark and breadcrumb subtitle are rendered and unmasked for session replay.
    const mark = options[0]?.querySelector('mark');
    expect(mark?.textContent).toBe('Pass');
    expect(options[0]?.textContent).toContain('Account › Security');
    expect(options[0]?.querySelector('[data-sentry-unmask]')).toBeTruthy();

    // Non-matching query announces empty state in live region and renders empty copy unmasked.
    await user.clear(input);
    await user.type(input, 'zzzz-missing');
    expect(within(screen.getByRole('listbox')).queryAllByRole('option')).toHaveLength(0);
    expect(input.getAttribute('aria-activedescendant')).toBeNull();
    expect(liveRegion.textContent).toBe('No matching settings');
    const emptyTexts = screen.getAllByText('No matching settings');
    const visibleEmpty = emptyTexts.find((node) => node.tagName === 'P');
    expect(visibleEmpty?.hasAttribute('data-sentry-unmask')).toBe(true);
  });

  it('supports ArrowDown, ArrowUp wrapping, Home, End, scrollIntoView, mouse-only hover, and Enter selection', async () => {
    const user = userEvent.setup();
    const onSelect = vi.fn<(entry: SettingsSearchEntry) => void>();
    const preloadMfa = vi.fn<() => void>();
    const scrollIntoViewMock = vi.fn<Element['scrollIntoView']>();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    render(<ComboboxHarness entries={buildFixtureEntries({ preloadMfa })} onSelect={onSelect} />);

    const input = screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
    await user.type(input, 'pass');

    const options = screen.getAllByRole('option');
    expect(options).toHaveLength(3);
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');

    // ArrowUp wraps from first to last.
    await user.keyboard('{ArrowUp}');
    expect(options[2]?.getAttribute('aria-selected')).toBe('true');
    expect(input.getAttribute('aria-activedescendant')).toBe(options[2]?.id);
    expect(scrollIntoViewMock).toHaveBeenCalledWith({ block: 'nearest' });

    // ArrowDown wraps from last back to first.
    await user.keyboard('{ArrowDown}');
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');

    // End jumps to last; Home returns to first.
    await user.keyboard('{End}');
    expect(options[2]?.getAttribute('aria-selected')).toBe('true');
    await user.keyboard('{Home}');
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');

    // Touch pointerMove does NOT move active index; mouse pointerMove DOES.
    fireEvent.pointerMove(options[2], { pointerType: 'touch' });
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');

    fireEvent.pointerMove(options[2], { pointerType: 'mouse' });
    expect(options[2]?.getAttribute('aria-selected')).toBe('true');
    expect(preloadMfa).toHaveBeenCalled();

    // Enter activates the highlighted option and clears + blurs on desktop.
    await user.keyboard('{Enter}');
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(onSelect.mock.calls[0]?.[0].id).toBe('account.mfa');
    expect(input.value).toBe('');
    expect(document.activeElement).not.toBe(input);
  });

  it('ignores keyboard navigation and Enter/Escape while an IME composition is active', async () => {
    const user = userEvent.setup();
    const onSelect = vi.fn<(entry: SettingsSearchEntry) => void>();

    render(<ComboboxHarness entries={buildFixtureEntries()} onSelect={onSelect} />);

    const input = screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
    await user.type(input, 'pass');
    const options = screen.getAllByRole('option');

    fireEvent.keyDown(input, { key: 'ArrowDown', isComposing: true });
    expect(options[0]?.getAttribute('aria-selected')).toBe('true');

    fireEvent.keyDown(input, { key: 'Enter', isComposing: true });
    expect(onSelect).not.toHaveBeenCalled();

    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 });
    expect(onSelect).not.toHaveBeenCalled();

    fireEvent.keyDown(input, { key: 'Escape', keyCode: 229 });
    expect(input.value).toBe('pass');
  });

  it('clears query on Escape without closing ModalShell, and allows Escape to close ModalShell once empty', async () => {
    const user = userEvent.setup();
    const onOpenChange = vi.fn<(open: boolean) => void>();

    function ModalHarness() {
      const [open, setOpen] = useState(true);
      const [query, setQuery] = useState('');
      return (
        <UiLabelsProvider labels={{ close: 'Close', back: 'Back', clear: 'Clear', searchPlaceholder: 'Search' }}>
          <ModalShell
            open={open}
            onOpenChange={(next) => {
              onOpenChange(next);
              setOpen(next);
            }}
            title="Settings"
            sidebar={
              <SettingsSearchCombobox
                entries={buildFixtureEntries()}
                query={query}
                onQueryChange={setQuery}
                onSelect={() => {}}
              />
            }
          >
            <div>Body</div>
          </ModalShell>
        </UiLabelsProvider>
      );
    }

    render(<ModalHarness />);

    const input = screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
    await user.type(input, 'theme');
    expect(input.value).toBe('theme');

    // First Escape clears the query while keeping ModalShell open.
    await user.keyboard('{Escape}');
    expect(input.value).toBe('');
    expect(onOpenChange).not.toHaveBeenCalledWith(false);
    expect(screen.getByRole('dialog')).toBeTruthy();

    // Second Escape (now empty) closes ModalShell.
    await user.keyboard('{Escape}');
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it('retains the search query after selecting a match on mobile viewports', async () => {
    const user = userEvent.setup();
    const onSelect = vi.fn<(entry: SettingsSearchEntry) => void>();

    render(<ComboboxHarness entries={buildFixtureEntries()} mobile onSelect={onSelect} />);

    const input = screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
    await user.type(input, 'about');

    expect(screen.getByRole('status').textContent).toBe('1 matching setting');
    // Entry whose sectionLabel matches label ("About") omits redundant breadcrumb subtitle.
    const option = screen.getByRole('option');
    expect(option.textContent).toBe('About');

    await user.click(option);
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(onSelect.mock.calls[0]?.[0].id).toBe('about.overview');
    expect(input.value).toBe('about');
  });

  it('clears SettingsOverlay searchQuery on tenant change while open and navigates standalone route destinations by default', async () => {
    const user = userEvent.setup();
    const onClose = vi.fn<() => void>();
    const onSelectSection = vi.fn<() => void>();
    const groups: readonly SettingsNavGroup[] = [
      {
        id: 'system',
        label: 'System',
        items: [
          {
            kind: 'section',
            id: 'account',
            label: 'Account',
            icon: CircleUserRound,
            render: () => <div>Account body</div>,
          },
        ],
      },
    ];
    const entries: readonly SettingsSearchEntry[] = [
      {
        id: 'host.plans',
        sectionId: 'plans',
        label: 'Plans',
        sectionLabel: 'Billing',
        keywords: ['plans', 'upgrade'],
        destination: { kind: 'route', href: '/plans' },
      },
    ];

    window.history.replaceState(null, '', '/settings/account');
    const { rerender } = render(
      <UiLabelsProvider labels={{ close: 'Close', back: 'Back', clear: 'Clear', searchPlaceholder: 'Search' }}>
        <SettingsOverlay
          open
          section="account"
          groups={groups}
          searchEntries={entries}
          activeTenantId="tnt_a"
          sectionResetKey="tnt_a"
          onClose={onClose}
          onSelectSection={onSelectSection}
        />
      </UiLabelsProvider>,
    );

    const searchInput = screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
    await user.type(searchInput, 'plans');
    expect(searchInput.value).toBe('plans');

    // Switching tenant while overlay remains open clears the stale query.
    rerender(
      <UiLabelsProvider labels={{ close: 'Close', back: 'Back', clear: 'Clear', searchPlaceholder: 'Search' }}>
        <SettingsOverlay
          open
          section="account"
          groups={groups}
          searchEntries={entries}
          activeTenantId="tnt_b"
          sectionResetKey="tnt_b"
          onClose={onClose}
          onSelectSection={onSelectSection}
        />
      </UiLabelsProvider>,
    );
    expect(screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' }).value).toBe('');

    // Selecting a route search entry without onSelectSearchEntry navigates and closes SettingsOverlay.
    await user.type(screen.getByRole<HTMLInputElement>('combobox', { name: 'Search settings' }), 'plans');
    await user.click(screen.getByRole('option'));
    expect(window.location.pathname).toBe('/plans');
    expect(onClose).toHaveBeenCalledTimes(1);
    window.history.replaceState(null, '', '/');
  });
});
