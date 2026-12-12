import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SectionAction, SettingsSection } from './SettingsSection';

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
