import { CalloutBanner, cn } from '@memoh/ui';
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { useSystemThemeFollow, useThemeMode } from '#shared/theme/colorMode';
import { Avatar3D } from './Avatar3D';

export type AuthFlowDirection = 'initial' | 'forward' | 'back';

export interface AuthShellProps {
  readonly headline: string;
  readonly subtitle?: ReactNode;
  /** Set to false when subtitle interpolates dynamic tenant or user data that must remain masked in Session Replay. */
  readonly unmaskSubtitle?: boolean;
  readonly noticeText?: string | null;
  readonly noticeTone?: 'info' | 'warning' | 'danger' | 'ok';
  /** Set to false when noticeText interpolates dynamic host or user data that must remain masked in Session Replay. */
  readonly unmaskNotice?: boolean;
  /** Optional inline recovery action rendered inside the notice banner. */
  readonly noticeAction?: ReactNode;
  /** Key passed to the animated flow container so stage transitions animate cleanly. */
  readonly flowKey?: string;
  /** Direction of the stage transition for forward/back vertical motion. */
  readonly flowDirection?: AuthFlowDirection;
  /** Optional top-right chrome slot (e.g., pre-login language switcher). */
  readonly topRight?: ReactNode;
  /** True during the brief post-authentication exit animation (bots show happy eyes). */
  readonly exiting?: boolean;
  /** True while a page-leaving redirect or initial boot fetch is in progress. */
  readonly busy?: boolean;
  /** Optional width constraint class for the centered auth column; defaults to max-w-[340px]. */
  readonly maxWidthClassName?: string;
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

export interface AuthBotsProps {
  readonly complete?: boolean;
  readonly className?: string;
}

export function AuthBots({ complete = false, className }: AuthBotsProps) {
  const { resolvedDark } = useThemeMode();
  const reducedMotion = prefersReducedMotion();

  return (
    <div
      aria-hidden="true"
      data-sentry-unblock=""
      className={cn('login-bots mb-[17px] flex items-center justify-center gap-1', className)}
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
  unmaskNotice = true,
  noticeAction,
  flowKey,
  flowDirection = 'initial',
  topRight,
  exiting = false,
  busy = false,
  maxWidthClassName = 'max-w-[340px]',
  children,
}: AuthShellProps) {
  useSystemThemeFollow();

  const sectionRef = useRef<HTMLElement>(null);
  const headerRef = useRef<HTMLElement>(null);
  const previousSectionTopRef = useRef<number | null>(null);
  const previousLayoutKeyRef = useRef<string | null>(null);
  const hasSubtitle = Boolean(subtitle);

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

  const layoutKey = `${flowKey}\0${headline}\0${hasSubtitle ? '1' : '0'}`;

  // FLIP the auth header when the centered section shifts vertically between stages.
  useLayoutEffect(() => {
    if (previousLayoutKeyRef.current === layoutKey) {
      return undefined;
    }
    previousLayoutKeyRef.current = layoutKey;
    const section = sectionRef.current;
    const header = headerRef.current;
    if (!section || !header || typeof header.animate !== 'function') {
      return undefined;
    }
    const top = section.offsetTop;
    const previous = previousSectionTopRef.current;
    previousSectionTopRef.current = top;
    if (previous === null || previous === top || prefersReducedMotion()) {
      return undefined;
    }
    const motion = header.animate([{ transform: `translateY(${previous - top}px)` }, { transform: 'translateY(0)' }], {
      duration: 280,
      easing: 'cubic-bezier(0.32, 0.72, 0, 1)',
    });
    return () => motion.cancel();
  }, [layoutKey]);

  return (
    <main
      aria-busy={busy || exiting || undefined}
      className={cn(
        'relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-surface px-6 pt-[calc(var(--safe-top,0px)+54px)] pb-[calc(var(--safe-bottom,0px)+24px)] text-ink max-md:bg-page md:pb-[calc(var(--safe-bottom,0px)+56px)] dark:bg-page',
        exiting && 'cursor-not-allowed',
      )}
    >
      {topRight && (
        <div
          className={cn(
            'absolute top-[calc(var(--safe-top,0px)+12px)] right-3 z-20 md:right-5 motion-safe:transition-opacity motion-safe:duration-[175ms] motion-safe:ease-out',
            exiting && 'pointer-events-none opacity-0',
          )}
        >
          {topRight}
        </div>
      )}

      <section
        ref={sectionRef}
        data-keyboard-focus={keyboardFocus || undefined}
        className={cn(
          'login-scope relative w-full will-change-transform motion-safe:transition-[opacity,scale] motion-safe:duration-[175ms] motion-safe:ease-out',
          maxWidthClassName,
          exiting ? 'scale-[0.88] opacity-0' : 'scale-100 opacity-100',
        )}
      >
        <header ref={headerRef}>
          <AuthBots complete={exiting} />

          <h1
            key={headline}
            data-sentry-unmask=""
            className={cn(
              'login-headline login-title-enter text-center',
              hasSubtitle ? 'mb-[11px] dark:mb-[20px]' : 'mb-[25px] dark:mb-[34px]',
            )}
          >
            {headline}
          </h1>

          <div className="login-collapse login-collapse--always" inert={!hasSubtitle || undefined}>
            <div>
              {subtitle && (
                <div
                  data-sentry-unmask={unmaskSubtitle ? '' : undefined}
                  className={cn(
                    'pt-0.5 pb-5',
                    typeof subtitle === 'string'
                      ? 'text-center text-[14px] leading-relaxed text-ink-2'
                      : 'flex w-full justify-center',
                  )}
                >
                  {subtitle}
                </div>
              )}
            </div>
          </div>
        </header>

        <div
          key={flowKey}
          data-direction={flowDirection}
          className="login-flow flex min-h-[164px] w-full flex-col dark:min-h-[198px]"
        >
          {noticeText && (
            <CalloutBanner tone={noticeTone} action={noticeAction} className="mb-4 w-full">
              <span data-sentry-unmask={unmaskNotice ? '' : undefined}>{noticeText}</span>
            </CalloutBanner>
          )}

          {children}
        </div>
      </section>
    </main>
  );
}
