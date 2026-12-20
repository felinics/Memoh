import { cn } from '@memoh/ui';
import type { ReactNode } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';

export interface AuthFullscreenLayoutProps {
  readonly title: string;
  readonly subtitle?: string;
  /** Set to false when subtitle interpolates dynamic tenant or user data that must remain masked in Session Replay. */
  readonly unmaskSubtitle?: boolean;
  readonly maxWidthClassName?: string;
  readonly children: ReactNode;
}

/**
 * Full-screen responsive auth shell used by standalone secondary auth pages
 * (tenant invitations, device authorization, and email-change cancellation).
 * Mobile renders borderless edge-to-edge on bg-page; desktop centers a rounded surface card.
 */
export function AuthFullscreenLayout({
  title,
  subtitle,
  unmaskSubtitle = true,
  maxWidthClassName = 'max-w-[420px]',
  children,
}: AuthFullscreenLayoutProps) {
  return (
    <main className="relative flex min-h-dvh w-full flex-col overflow-y-auto bg-page text-ink md:items-center md:justify-center md:px-4 md:py-10">
      <div aria-hidden="true" className="h-[calc(var(--safe-top,0px)+20px)] shrink-0 md:hidden" />

      <div
        className={cn(
          'flex w-full flex-1 flex-col px-5 pt-2 pb-[calc(var(--safe-bottom,0px)+20px)] md:flex-none md:rounded-2xl md:border md:border-card-border md:bg-surface md:p-6',
          maxWidthClassName,
        )}
      >
        <div className="mb-6 flex items-start gap-3">
          <img
            src={memohLogoUrl}
            alt=""
            aria-hidden="true"
            data-sentry-unblock=""
            className="mt-0.5 size-9 shrink-0 select-none"
          />
          <div className="flex min-w-0 flex-1 flex-col gap-1">
            <h1
              data-sentry-unmask=""
              className="text-[24px] leading-tight font-semibold tracking-[-0.4px] text-ink md:text-[19px] md:font-medium md:tracking-[-0.2px]"
            >
              {title}
            </h1>
            {subtitle && (
              <p
                data-sentry-unmask={unmaskSubtitle ? '' : undefined}
                className="truncate text-[15px] leading-relaxed text-ink-2 md:text-[13.5px]"
              >
                {subtitle}
              </p>
            )}
          </div>
        </div>

        <div className="flex flex-1 flex-col md:flex-none">{children}</div>
      </div>
    </main>
  );
}
