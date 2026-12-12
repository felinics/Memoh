import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { UiLabelsProvider } from '../primitives/ui-labels';
import { ModalShell } from './ModalShell';

describe('ModalShell', () => {
  afterEach(() => {
    cleanup();
  });

  it('inherits closeLabel, menuLabel, and fallback ariaTitle from UiLabelsProvider', () => {
    render(
      <UiLabelsProvider labels={{ close: 'Dismiss panel', navigation: 'Open sections', settings: 'Preferences' }}>
        <ModalShell open onOpenChange={() => {}} sidebar={<div>Sidebar items</div>}>
          <div>Panel content</div>
        </ModalShell>
      </UiLabelsProvider>,
    );

    expect(screen.getAllByRole('button', { name: 'Dismiss panel' }).length).toBeGreaterThan(0);
    expect(screen.getByRole('navigation', { name: 'Preferences' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Preferences' })).toBeTruthy();
  });

  it('uses navigation menuLabel on mobile trigger and allows explicit prop overrides', () => {
    render(
      <UiLabelsProvider labels={{ close: 'Provider close', navigation: 'Provider nav', settings: 'Provider title' }}>
        <ModalShell
          open
          onOpenChange={() => {}}
          title="Account"
          closeLabel="Explicit close"
          menuLabel="Explicit menu"
          sidebar={<div>Sidebar items</div>}
        >
          <div>Panel content</div>
        </ModalShell>
      </UiLabelsProvider>,
    );

    expect(screen.getAllByRole('button', { name: 'Explicit close' }).length).toBeGreaterThan(0);
    expect(screen.getByRole('button', { name: 'Explicit menu' })).toBeTruthy();
    expect(screen.getByRole('navigation', { name: 'Account' })).toBeTruthy();
  });

  it('closes the mobile navigation drawer even when clicking the currently active nav item', () => {
    const onSelect = vi.fn<() => void>();
    render(
      <ModalShell
        open
        onOpenChange={() => {}}
        title="Account"
        scrollResetKey="account"
        sidebar={
          <button type="button" aria-current="page" onClick={onSelect}>
            Account
          </button>
        }
      >
        <div>Panel content</div>
      </ModalShell>,
    );

    const nav = screen.getByRole('navigation', { name: 'Account' });
    expect(nav.getAttribute('data-mobile-open')).toBe('false');

    fireEvent.click(screen.getByRole('button', { name: 'Navigation' }));
    expect(nav.getAttribute('data-mobile-open')).toBe('true');

    fireEvent.click(screen.getByRole('button', { name: 'Account' }));
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(nav.getAttribute('data-mobile-open')).toBe('false');
  });
});
