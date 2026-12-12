import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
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
});
