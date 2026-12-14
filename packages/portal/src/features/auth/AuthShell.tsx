import { CalloutBanner, IconButton, cn } from '@memoh/ui';
import { Moon, Sun } from 'lucide-react';
import type { ReactNode } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { SUPPORTED_LOCALES, useLocale, useMessages } from '#shared/i18n';
import { useThemeMode } from '#shared/theme/colorMode';
import { DotMatrixBg } from './DotMatrixBg';

export interface AuthShellProps {
  readonly headline: string;
  readonly subtitle?: ReactNode;
  /** Set to false when subtitle interpolates dynamic tenant or user data that must remain masked in Session Replay. */
  readonly unmaskSubtitle?: boolean;
  readonly noticeText?: string | null;
  readonly noticeTone?: 'info' | 'warning' | 'danger' | 'ok';
  readonly children: ReactNode;
}

const CENTER_CLARITY_VEIL_STYLE = {
  background:
    'radial-gradient(ellipse 22rem 18rem at 50% 48%, color-mix(in srgb, var(--page) 34%, transparent) 0%, color-mix(in srgb, var(--page) 14%, transparent) 52%, transparent 100%)',
} as const;

export function AuthBackdrop() {
  return (
    <>
      <DotMatrixBg className="fixed inset-0" />
      <div aria-hidden="true" className="pointer-events-none fixed inset-0" style={CENTER_CLARITY_VEIL_STYLE} />
    </>
  );
}

export function AuthTopBar() {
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
    <div className="fixed top-4 right-4 z-20 flex items-center gap-1 rounded-[var(--radius-control)] border border-line/80 bg-page/75 p-0.5 backdrop-blur-sm">
      <div className="inline-flex items-center">
        {SUPPORTED_LOCALES.map((item) => (
          <button
            key={item.code}
            type="button"
            data-sentry-unmask=""
            onClick={() => setLocale(item.code)}
            className={cn(
              'h-7 cursor-pointer rounded-[calc(var(--radius-control)-2px)] px-2 text-[12px] transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
              locale === item.code ? 'bg-selected/90 font-medium text-ink' : 'text-ink-3 hover:text-ink',
            )}
          >
            {item.shortLabel}
          </button>
        ))}
      </div>
      <span aria-hidden="true" className="mx-0.5 h-3.5 w-px bg-line" />
      <IconButton
        label={resolvedDark ? m.appearance_themeLight() : m.appearance_themeDark()}
        size="sm"
        onClick={toggleTheme}
        className="size-7 rounded-[calc(var(--radius-control)-2px)]"
      >
        {resolvedDark ? <Sun size={14} strokeWidth={1.75} /> : <Moon size={14} strokeWidth={1.75} />}
      </IconButton>
    </div>
  );
}

export function AuthShell({
  headline,
  subtitle,
  unmaskSubtitle = true,
  noticeText,
  noticeTone = 'warning',
  children,
}: AuthShellProps) {
  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-page px-6 pt-16 pb-10 text-ink">
      <AuthBackdrop />
      <AuthTopBar />

      <section className="login-scope relative z-10 flex w-full max-w-[22rem] flex-col items-center gap-5 sm:-translate-y-4">
        <div className="flex flex-col items-center gap-3 text-center">
          <img src={memohLogoUrl} alt="" aria-hidden="true" data-sentry-unblock="" className="size-14 select-none" />
          <div className="flex flex-col items-center gap-2">
            <h1 data-sentry-unmask="" className="login-headline">
              {headline}
            </h1>
            {subtitle && (
              <div
                data-sentry-unmask={unmaskSubtitle ? '' : undefined}
                className={
                  typeof subtitle === 'string'
                    ? 'max-w-[19rem] text-[13.5px] leading-relaxed text-ink-3'
                    : 'flex w-full justify-center pt-1'
                }
              >
                {subtitle}
              </div>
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
