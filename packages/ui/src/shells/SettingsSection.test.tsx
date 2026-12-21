import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SectionAction, SettingsRow, SettingsRowLink, SettingsSection } from './SettingsSection';

describe('SectionAction', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('replaces leadingIcon with Spinner, disables button, and sets aria-busy while loading', () => {
    const onClick = vi.fn<() => void>();
    const actionRef = createRef<HTMLButtonElement>();

    const { rerender } = render(
      <SettingsSection
        title="Preferences"
        action={
          <SectionAction ref={actionRef} leadingIcon={<span data-testid="reset-icon">icon</span>} onClick={onClick}>
            Reset defaults
          </SectionAction>
        }
      >
        <div>Body</div>
      </SettingsSection>,
    );

    const idleButton = screen.getByRole('button', { name: /Reset defaults/i });
    expect(actionRef.current).toBeInstanceOf(HTMLButtonElement);
    expect(idleButton.className).toContain('leading-4');
    expect(idleButton.hasAttribute('disabled')).toBe(false);
    expect(idleButton.getAttribute('aria-busy')).toBeNull();
    expect(idleButton.getAttribute('data-loading')).toBeNull();
    expect(screen.getByTestId('reset-icon')).toBeTruthy();

    fireEvent.click(idleButton);
    expect(onClick).toHaveBeenCalledTimes(1);

    rerender(
      <SettingsSection
        title="Preferences"
        action={
          <SectionAction
            ref={actionRef}
            loading
            leadingIcon={<span data-testid="reset-icon">icon</span>}
            onClick={onClick}
          >
            Reset defaults
          </SectionAction>
        }
      >
        <div>Body</div>
      </SettingsSection>,
    );

    const busyButton = screen.getByRole('button', { name: /Reset defaults/i });
    expect(busyButton.hasAttribute('disabled')).toBe(true);
    expect(busyButton.getAttribute('aria-busy')).toBe('true');
    expect(busyButton.getAttribute('data-loading')).toBe('true');
    expect(screen.queryByTestId('reset-icon')).toBeNull();
    expect(busyButton.querySelector('[data-slot="spinner"]')).toBeTruthy();

    fireEvent.click(busyButton);
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  it('prepends Spinner before children when loading without leadingIcon', () => {
    const onClick = vi.fn<() => void>();

    render(
      <SectionAction loading onClick={onClick}>
        Export CSV
      </SectionAction>,
    );

    const button = screen.getByRole('button', { name: 'Export CSV' });
    expect(button.hasAttribute('disabled')).toBe(true);
    expect(button.getAttribute('aria-busy')).toBe('true');
    expect(button.getAttribute('data-loading')).toBe('true');

    const spinner = button.querySelector('[data-slot="spinner"]');
    expect(spinner).toBeTruthy();
    expect(button.firstElementChild?.contains(spinner)).toBe(true);

    fireEvent.click(button);
    expect(onClick).not.toHaveBeenCalled();
  });
});

describe('SettingsSection and SettingsRow layout', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('wraps rows in GroupedCard with 56px/72px desktop sizing, divider classes, and interactive row actions', () => {
    const onRowClick = vi.fn<() => void>();
    const onLinkClick = vi.fn<() => void>();

    const { container } = render(
      <SettingsSection title="General" dividerInset="14px" footer={<button type="button">Save</button>}>
        <SettingsRow label="Display name" active>
          <span>Alice</span>
        </SettingsRow>
        <SettingsRow label="Email alerts" description="Receive updates for critical events" onClick={onRowClick} />
        <SettingsRow>
          <SettingsRowLink label="Open details" onClick={onLinkClick}>
            <span>Custom detail row</span>
          </SettingsRowLink>
        </SettingsRow>
      </SettingsSection>,
    );

    const card = container.querySelector<HTMLElement>('[data-slot="settings-section-card"]');
    expect(card).toBeTruthy();
    expect(card?.className).toContain('inset-ring');
    expect(card?.className).toContain('grouped-card-rows');
    expect(card?.style.getPropertyValue('--divider-inset')).toBe('14px');

    expect(container.querySelector('.settings-footer-divider')).toBeTruthy();
    expect(container.querySelector('[data-slot="settings-section-footer"]')).toBeTruthy();

    const activeRow = screen.getByText('Display name').closest('.group\\/row');
    expect(activeRow?.className).toContain('settings-row-active');
    expect(activeRow?.className).toContain('md:min-h-14');

    const actionRow = screen.getByRole('button', { name: /Email alerts/i });
    expect(actionRow.className).toContain('settings-row-action');
    expect(actionRow.className).toContain('md:has-[.settings-row-caption]:min-h-[72px]');
    expect(actionRow.querySelector('.settings-row-caption')).toBeTruthy();
    expect(actionRow.querySelector('.settings-row-divider')).toBeTruthy();
    fireEvent.click(actionRow);
    expect(onRowClick).toHaveBeenCalledTimes(1);

    const rowLink = screen.getByRole('button', { name: 'Open details' });
    expect(rowLink.className).toContain('settings-row-action');
    fireEvent.click(rowLink);
    expect(onLinkClick).toHaveBeenCalledTimes(1);
  });

  it('adds desktop vertical padding for top-aligned rows while preserving summary sizing and pad overrides', () => {
    render(
      <SettingsSection title="Storage">
        <SettingsRow label="Default centered row" />
        <SettingsRow align="start">
          <div>Multi-line custom row</div>
        </SettingsRow>
        <SettingsRow align="start" pad="md:py-2">
          <div>Custom padded row</div>
        </SettingsRow>
        <SettingsRow align="start" summary>
          <div>Summary row</div>
        </SettingsRow>
      </SettingsSection>,
    );

    const centeredRow = screen.getByText('Default centered row').closest('.group\\/row');
    expect(centeredRow?.className).not.toContain('md:py-3.5');

    const topAlignedRow = screen.getByText('Multi-line custom row').closest('.group\\/row');
    expect(topAlignedRow?.className).toContain('md:py-3.5');
    expect(topAlignedRow?.className).toContain('md:has-[.settings-row-caption]:min-h-[72px]');

    const customPaddedRow = screen.getByText('Custom padded row').closest('.group\\/row');
    expect(customPaddedRow?.className).toContain('md:py-2');
    expect(customPaddedRow?.className).not.toContain('md:py-3.5');

    const summaryRow = screen.getByText('Summary row').closest('.group\\/row');
    expect(summaryRow?.className).toContain('md:py-2.5');
    expect(summaryRow?.className).not.toContain('md:py-3.5');
  });
});
