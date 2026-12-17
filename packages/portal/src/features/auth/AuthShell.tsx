import { CalloutBanner, cn } from '@memoh/ui';
import { useEffect, useState, type ReactNode } from 'react';
import { useSystemThemeFollow, useThemeMode } from '#shared/theme/colorMode';
import { Avatar3D } from './Avatar3D';

export interface AuthShellProps {
  readonly headline: string;
  readonly subtitle?: ReactNode;
  /** Set to false when subtitle interpolates dynamic tenant or user data that must remain masked in Session Replay. */
  readonly unmaskSubtitle?: boolean;
  readonly noticeText?: string | null;
  readonly noticeTone?: 'info' | 'warning' | 'danger' | 'ok';
  /** Key passed to the animated flow container so stage transitions fade in cleanly. */
  readonly flowKey?: string;
  /** True during the brief post-authentication exit animation (bots show happy eyes). */
  readonly exiting?: boolean;
  /** True while a page-leaving redirect or initial boot fetch is in progress. */
  readonly busy?: boolean;
  readonly children: ReactNode;
}

const LOGIN_BOTS = [
  { shape: 'star', color: 'amber', eyes: 'dot', mouth: 'smile', hw: 'none', size: 55 },
  { shape: 'memoh', color: 'teal', eyes: 'tilt', mouth: 'memoh', hw: 'ant-memoh', size: 79 },
  { shape: 'ghost', color: 'purple', eyes: 'oval', mouth: 'cat', hw: 'cat-ears', size: 56 },
] as const;

export function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

function LoginBots({ complete }: { readonly complete: boolean }) {
  const { resolvedDark } = useThemeMode();
  const reducedMotion = prefersReducedMotion();

  return (
    <div
      aria-hidden="true"
      data-sentry-unblock=""
      className="login-bots mb-[17px] flex items-center justify-center gap-1"
    >
      {LOGIN_BOTS.map(({ size, ...bot }) => (
        <Avatar3D
          key={bot.shape}
          config={{ ...bot, eyes: complete ? 'happy' : bot.eyes, face: 'none' }}
          size={size}
          seedKey={bot.shape}
          isDark={resolvedDark}
          follow={!complete}
          gazeScope="window"
          clickToPoke
          reducedMotion={reducedMotion}
        />
      ))}
    </div>
  );
}

export function AuthShell({
  headline,
  subtitle,
  unmaskSubtitle = true,
  noticeText,
  noticeTone = 'warning',
  flowKey,
  exiting = false,
  busy = false,
  children,
}: AuthShellProps) {
  useSystemThemeFollow();

  // Text inputs can match :focus-visible even after a pointer click; track Tab vs pointer so
  // keyboard users still get a crisp focus border while mouse clicks stay calm.
  const [keyboardFocus, setKeyboardFocus] = useState(true);
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Tab') setKeyboardFocus(true);
    };
    const onPointerDown = () => setKeyboardFocus(false);
    window.addEventListener('keydown', onKeyDown, true);
    window.addEventListener('pointerdown', onPointerDown, true);
    return () => {
      window.removeEventListener('keydown', onKeyDown, true);
      window.removeEventListener('pointerdown', onPointerDown, true);
    };
  }, []);

  return (
    <main
      aria-busy={busy || exiting || undefined}
      className={cn(
        'relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-surface px-6 pt-[calc(var(--safe-top,0px)+54px)] pb-[calc(var(--safe-bottom,0px)+56px)] text-ink dark:bg-page',
        exiting && 'cursor-not-allowed',
      )}
    >
      <section
        data-keyboard-focus={keyboardFocus || undefined}
        className={cn(
          'login-scope relative w-full max-w-[340px] motion-safe:transition-[opacity,scale] motion-safe:duration-[175ms] motion-safe:ease-out',
          exiting ? 'scale-[0.88] opacity-0' : 'scale-100 opacity-100',
        )}
      >
        <LoginBots complete={exiting} />

        <h1
          data-sentry-unmask=""
          className={cn('login-headline text-center', subtitle ? 'mb-2' : 'mb-[25px] dark:mb-[34px]')}
        >
          {headline}
        </h1>

        <div key={flowKey} className="login-flow flex min-h-[130px] w-full flex-col dark:min-h-[198px]">
          {subtitle && (
            <div
              data-sentry-unmask={unmaskSubtitle ? '' : undefined}
              className={cn(
                'mb-5',
                typeof subtitle === 'string'
                  ? 'text-center text-[14px] leading-relaxed text-ink-2'
                  : 'flex w-full justify-center',
              )}
            >
              {subtitle}
            </div>
          )}

          {noticeText && (
            <CalloutBanner tone={noticeTone} className="mb-4 w-full">
              <span data-sentry-unmask="">{noticeText}</span>
            </CalloutBanner>
          )}

          {children}
        </div>
      </section>
    </main>
  );
}
