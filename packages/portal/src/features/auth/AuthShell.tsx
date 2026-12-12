import { CalloutBanner, IconButton, cn } from '@memoh/ui';
import { Moon, Sun } from 'lucide-react';
import type { ReactNode } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { SUPPORTED_LOCALES, useLocale, useMessages } from '#shared/i18n';
import { useThemeMode } from '#shared/theme/colorMode';
import { DotMatrixBg } from './DotMatrixBg';

export interface AuthShellProps {
  readonly headline: string;
  readonly subtitle?: string;
  /** Set to false when subtitle interpolates dynamic tenant or user data that must remain masked in Session Replay. */
  readonly unmaskSubtitle?: boolean;
  readonly noticeText?: string | null;
  readonly noticeTone?: 'info' | 'warning' | 'danger' | 'ok';
  readonly children: ReactNode;
}

export function AuthShell({
  headline,
  subtitle,
  unmaskSubtitle = true,
  noticeText,
  noticeTone = 'warning',
  children,
}: AuthShellProps) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { mode: themeMode, setMode: setThemeMode } = useThemeMode();

  const resolvedDark =
    themeMode === 'dark' ||
    (themeMode === 'system' &&
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-color-scheme: dark)').matches);

  function toggleTheme() {
    setThemeMode(resolvedDark ? 'light' : 'dark');
  }

  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-hidden bg-page px-6 py-10 text-ink">
      <DotMatrixBg className="absolute inset-0" />

      <div className="absolute top-4 right-4 z-10 flex items-center gap-1.5">
        <div className="inline-flex items-center rounded-[var(--radius-control)] border border-line bg-surface/80 p-0.5 backdrop-blur-sm">
          {SUPPORTED_LOCALES.map((item) => (
            <button
              key={item.code}
              type="button"
              data-sentry-unmask=""
              onClick={() => setLocale(item.code)}
              className={cn(
                'h-7 cursor-pointer rounded-[calc(var(--radius-control)-2px)] px-2 text-[12px] transition-colors',
                locale === item.code ? 'bg-selected font-medium text-ink' : 'text-ink-3 hover:text-ink',
              )}
            >
              {item.shortLabel}
            </button>
          ))}
        </div>
        <IconButton
          label={resolvedDark ? m.appearance_themeLight() : m.appearance_themeDark()}
          onClick={toggleTheme}
          className="border border-line bg-surface/80 backdrop-blur-sm"
        >
          {resolvedDark ? <Sun size={15} /> : <Moon size={15} />}
        </IconButton>
      </div>

      <section className="login-scope relative z-10 flex w-full max-w-[23rem] -translate-y-4 flex-col items-center gap-5">
        <div className="flex flex-col items-center gap-3 text-center">
          <img src={memohLogoUrl} alt="" aria-hidden="true" data-sentry-unblock="" className="size-14 select-none" />
          <div className="flex flex-col items-center gap-2">
            <h1 data-sentry-unmask="" className="login-headline">
              {headline}
            </h1>
            {subtitle && (
              <p
                data-sentry-unmask={unmaskSubtitle ? '' : undefined}
                className="max-w-[20rem] text-[13.5px] leading-relaxed text-ink-3"
              >
                {subtitle}
              </p>
            )}
          </div>
        </div>

        {noticeText && (
          <CalloutBanner tone={noticeTone} className="w-full">
            <span data-sentry-unmask="">{noticeText}</span>
          </CalloutBanner>
        )}

        {children}
      </section>
    </main>
  );
}
