import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { AuthShell } from './AuthShell';

const NEGATIVE_TOP_MARGIN_CLASS = /(?:^|\s)(?:[a-z0-9:-]+:)?(?:-mt-|mt-\[-)/;

describe('AuthShell', () => {
  afterEach(() => {
    cleanup();
  });

  it('keeps subtitle content inside .login-collapse free of negative top margins so overflow:hidden cannot clip it', () => {
    const { container } = render(
      <AuthShell
        headline="Create account"
        subtitle={
          <div className="login-identity-pill inline-flex items-center gap-2 px-3.5 py-1.5 text-[14px] font-medium text-ink">
            <span>alice@example.com</span>
          </div>
        }
      >
        <div>Body</div>
      </AuthShell>,
    );

    const heading = screen.getByRole('heading', { level: 1, name: 'Create account' });
    expect(heading.className).toContain('mb-[11px]');
    expect(heading.className).toContain('dark:mb-[20px]');

    const collapse = container.querySelector('.login-collapse');
    expect(collapse).not.toBeNull();
    expect(collapse?.hasAttribute('inert')).toBe(false);

    const descendants = Array.from(collapse!.querySelectorAll('*'));
    expect(descendants.length).toBeGreaterThan(0);
    for (const el of descendants) {
      expect(el.getAttribute('class') ?? '').not.toMatch(NEGATIVE_TOP_MARGIN_CLASS);
    }

    const subtitleWrapper = collapse!.querySelector(':scope > div > div');
    expect(subtitleWrapper).not.toBeNull();
    expect(subtitleWrapper?.className).toContain('pt-0.5');
    expect(subtitleWrapper?.className).toContain('pb-5');
    expect(subtitleWrapper?.querySelector('.login-identity-pill')).not.toBeNull();
  });

  it('renders plain text subtitles without negative top margins inside .login-collapse', () => {
    const { container } = render(
      <AuthShell headline="Verify your identity" subtitle="Enter the 6-digit code from your authenticator app.">
        <div>Body</div>
      </AuthShell>,
    );

    const collapse = container.querySelector('.login-collapse');
    expect(collapse).not.toBeNull();
    expect(collapse?.hasAttribute('inert')).toBe(false);

    for (const el of collapse!.querySelectorAll('*')) {
      expect(el.getAttribute('class') ?? '').not.toMatch(NEGATIVE_TOP_MARGIN_CLASS);
    }

    expect(screen.getByText('Enter the 6-digit code from your authenticator app.')).toBeTruthy();
  });

  it('collapses .login-collapse cleanly with inert and default heading spacing when subtitle is omitted', () => {
    const { container } = render(
      <AuthShell headline="Welcome back">
        <div>Body</div>
      </AuthShell>,
    );

    const heading = screen.getByRole('heading', { level: 1, name: 'Welcome back' });
    expect(heading.className).toContain('mb-[25px]');
    expect(heading.className).toContain('dark:mb-[34px]');

    const collapse = container.querySelector('.login-collapse');
    expect(collapse).not.toBeNull();
    expect(collapse?.hasAttribute('inert')).toBe(true);
    expect(collapse?.querySelector(':scope > div')?.childElementCount).toBe(0);

    const section = container.querySelector('section.login-scope');
    expect(section?.className).toContain('will-change-transform');
    expect(section?.className).toContain('scale-100');
  });
});
