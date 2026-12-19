import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CollapsibleSectionHeader } from './CollapsibleSectionHeader';
import { ExpandableSettingsRow } from './ExpandableSettingsRow';
import { SettingsSection } from './SettingsSection';

describe('ExpandableSettingsRow and CollapsibleSectionHeader', () => {
  afterEach(() => {
    cleanup();
  });

  it('toggles expanded state, aria-expanded, and inert panel body inside SettingsSection', () => {
    const onOpenChange = vi.fn<(open: boolean) => void>();

    const { container } = render(
      <SettingsSection title="Events">
        <ExpandableSettingsRow
          label="API key created"
          description="2026-12-11"
          trailing={<span>Actor</span>}
          onOpenChange={onOpenChange}
        >
          <div>Detailed metadata payload</div>
        </ExpandableSettingsRow>
      </SettingsSection>,
    );

    const trigger = screen.getByRole('button', { name: /API key created/i });
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    expect(trigger.className).toContain('settings-row-action');
    expect(trigger.className).toContain('md:min-h-14');
    expect(container.querySelector('.settings-row-divider')).toBeTruthy();
    const panelId = trigger.getAttribute('aria-controls');
    expect(panelId).toBeTruthy();

    const panel = panelId ? container.querySelector(`[id="${panelId}"]`) : null;
    expect(panel?.getAttribute('data-open')).toBe('false');
    expect(panel?.getAttribute('aria-hidden')).toBe('true');

    fireEvent.click(trigger);

    expect(trigger.getAttribute('aria-expanded')).toBe('true');
    expect(panel?.getAttribute('data-open')).toBe('true');
    expect(panel?.getAttribute('aria-hidden')).toBeNull();
    expect(onOpenChange).toHaveBeenCalledWith(true);
  });

  it('toggles CollapsibleSectionHeader and reports aria-expanded accurately', () => {
    const onToggle = vi.fn<() => void>();

    const { rerender } = render(
      <CollapsibleSectionHeader
        label="Advanced controls"
        collapsed={true}
        contentId="advanced-panel"
        onToggle={onToggle}
        meta={<span>3</span>}
      />,
    );

    const btn = screen.getByRole('button', { name: /Advanced controls/i });
    expect(btn.getAttribute('aria-expanded')).toBe('false');
    expect(btn.getAttribute('aria-controls')).toBe('advanced-panel');

    fireEvent.click(btn);
    expect(onToggle).toHaveBeenCalledTimes(1);

    rerender(
      <CollapsibleSectionHeader
        label="Advanced controls"
        collapsed={false}
        contentId="advanced-panel"
        onToggle={onToggle}
      />,
    );
    expect(screen.getByRole('button', { name: /Advanced controls/i }).getAttribute('aria-expanded')).toBe('true');
  });
});
