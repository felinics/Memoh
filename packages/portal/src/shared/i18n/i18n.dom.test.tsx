import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { getActiveLocale, initLocale, setActiveLocale, useLocale, useMessages } from './index';

function LocaleProbe() {
  const { locale, setLocale } = useLocale();
  const m = useMessages();
  return (
    <div>
      <span data-testid="locale">{locale}</span>
      <span data-testid="save-label">{m.common_save()}</span>
      <span data-testid="join-label">{m.auth_signupCompleteJoinTeamSubtitle({ team: 'Acme' })}</span>
      <button type="button" onClick={() => setLocale('zh-CN')}>
        to-zh
      </button>
      <button type="button" onClick={() => setLocale('ja-JP')}>
        to-ja
      </button>
      <button type="button" onClick={() => setLocale('en-US')}>
        to-en
      </button>
    </div>
  );
}

describe('Portal i18n React hooks & browser persistence', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
  });

  afterEach(() => {
    cleanup();
    window.localStorage.clear();
    setActiveLocale('en-US');
  });

  it('hydrates active locale from localStorage on initLocale and syncs document.documentElement.lang', () => {
    window.localStorage.setItem('memoh:locale', 'ja-JP');
    expect(initLocale()).toBe('ja-JP');
    expect(getActiveLocale()).toBe('ja-JP');
    expect(document.documentElement.lang).toBe('ja-JP');
  });

  it('re-renders consumers reactively on setLocale and persists to localStorage and html[lang]', () => {
    render(<LocaleProbe />);
    expect(screen.getByTestId('locale').textContent).toBe('en-US');
    expect(screen.getByTestId('save-label').textContent).toBe('Save');
    expect(screen.getByTestId('join-label').textContent).toBe(
      'Review your details to create your account and join Acme.',
    );

    fireEvent.click(screen.getByText('to-zh'));
    expect(screen.getByTestId('locale').textContent).toBe('zh-CN');
    expect(window.localStorage.getItem('memoh:locale')).toBe('zh-CN');
    expect(document.documentElement.lang).toBe('zh-CN');
    expect(/[\u4e00-\u9fff]/.test(screen.getByTestId('save-label').textContent ?? '')).toBe(true);
    expect(screen.getByTestId('join-label').textContent).toContain('Acme');

    fireEvent.click(screen.getByText('to-ja'));
    expect(screen.getByTestId('locale').textContent).toBe('ja-JP');
    expect(window.localStorage.getItem('memoh:locale')).toBe('ja-JP');
    expect(document.documentElement.lang).toBe('ja-JP');
    expect(/[\u3040-\u30ff]/.test(screen.getByTestId('join-label').textContent ?? '')).toBe(true);
    expect(screen.getByTestId('join-label').textContent).toContain('Acme');

    fireEvent.click(screen.getByText('to-en'));
    expect(screen.getByTestId('locale').textContent).toBe('en-US');
    expect(window.localStorage.getItem('memoh:locale')).toBe('en-US');
    expect(document.documentElement.lang).toBe('en-US');
    expect(screen.getByTestId('save-label').textContent).toBe('Save');
  });
});
