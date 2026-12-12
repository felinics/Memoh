import { AlertTriangle, CheckCircle2, Info, XCircle } from 'lucide-react';
import type { ReactNode } from 'react';
import { cn } from '#shared/lib/cn';

export interface CalloutBannerProps {
  readonly tone?: 'info' | 'ok' | 'warning' | 'danger';
  readonly title?: ReactNode;
  readonly children: ReactNode;
  readonly action?: ReactNode;
  readonly className?: string;
}

export function CalloutBanner({ tone = 'info', title, children, action, className }: CalloutBannerProps) {
  const Icon = tone === 'danger' ? XCircle : tone === 'warning' ? AlertTriangle : tone === 'ok' ? CheckCircle2 : Info;
  const toneClass =
    tone === 'danger'
      ? 'border-danger/30 bg-danger/8 text-danger'
      : tone === 'warning'
        ? 'border-status-warning/35 bg-status-warning/10 text-ink'
        : tone === 'ok'
          ? 'border-status-ok/35 bg-status-ok/10 text-ink'
          : 'border-card-border bg-inset text-ink';
  return (
    <div
      role={tone === 'danger' ? 'alert' : 'status'}
      className={cn(
        'flex items-start gap-2.5 rounded-[var(--radius-xl)] border px-3.5 py-2.5 text-[13px] leading-relaxed',
        toneClass,
        className,
      )}
    >
      <Icon
        className={cn(
          'mt-0.5 size-4 shrink-0',
          tone === 'danger'
            ? 'text-danger'
            : tone === 'warning'
              ? 'text-status-warning'
              : tone === 'ok'
                ? 'text-status-ok'
                : 'text-accent',
        )}
        aria-hidden="true"
      />
      <div className="min-w-0 flex-1">
        {title && <div className="font-medium text-ink">{title}</div>}
        <div className={cn(tone === 'danger' ? 'text-danger' : 'text-ink-2')}>{children}</div>
      </div>
      {action && <div className="shrink-0">{action}</div>}
    </div>
  );
}
