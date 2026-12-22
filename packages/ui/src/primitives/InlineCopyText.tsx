import { Check, Copy } from 'lucide-react';
import type { ComponentPropsWithRef, ReactNode } from 'react';
import { cn } from './cn';
import { useUiLabels } from './ui-labels';
import { useCopyFeedback } from './useCopyFeedback';

export interface InlineCopyTextProps extends Omit<ComponentPropsWithRef<'button'>, 'children' | 'value' | 'onCopy'> {
  /** Text rendered inside the button. */
  readonly children: ReactNode;
  /** Explicit clipboard payload; defaults to `children` when `children` is a string. */
  readonly value?: string;
  /** Muted monospace text that brightens on hover (`mono-secondary`) or full primary (`mono`). */
  readonly variant?: 'mono' | 'mono-secondary';
  /** Truncate long values to a single line with ellipsis. Defaults to `true`. */
  readonly truncate?: boolean;
  readonly copyLabel?: string;
  readonly copiedLabel?: string;
  readonly onCopyResult?: (copied: boolean) => void;
}

/**
 * Compact, borderless inline copy control for IDs and short technical values.
 * Stays quiet at rest; hover or keyboard focus brightens the text and reveals the copy icon.
 */
export function InlineCopyText({
  children,
  value,
  variant = 'mono-secondary',
  truncate = true,
  copyLabel,
  copiedLabel,
  onCopyResult,
  title,
  className,
  onClick,
  ref,
  ...rest
}: InlineCopyTextProps) {
  const labels = useUiLabels();
  const resolvedCopyLabel = copyLabel ?? labels.copy;
  const resolvedCopiedLabel = copiedLabel ?? labels.copied;
  const { copied, copy } = useCopyFeedback(1500);
  const payload = value ?? (typeof children === 'string' ? children : '');

  async function handleCopy() {
    if (!payload) return;
    const ok = await copy(payload);
    onCopyResult?.(ok);
  }

  return (
    <button
      {...rest}
      ref={ref}
      type="button"
      data-slot="inline-copy-text"
      data-copied={copied ? '' : undefined}
      title={title ?? (payload || undefined)}
      aria-label={copied ? resolvedCopiedLabel : resolvedCopyLabel}
      onClick={(event) => {
        onClick?.(event);
        if (!event.defaultPrevented) {
          void handleCopy();
        }
      }}
      className={cn(
        'group/inline-copy relative inline-flex max-w-full min-w-0 cursor-pointer items-center gap-1.5 rounded-xs border-0 bg-transparent p-0 text-left font-mono outline-none',
        'transition-colors duration-150 focus-visible:ring-2 focus-visible:ring-accent',
        variant === 'mono-secondary'
          ? copied
            ? 'text-ink'
            : 'text-ink-3 hover:text-ink focus-visible:text-ink'
          : 'text-ink',
        className,
      )}
    >
      <span className={cn('min-w-0', truncate ? 'truncate' : 'break-all')}>{children}</span>
      {copied ? (
        <Check size={14} strokeWidth={1.85} aria-hidden="true" className="shrink-0 text-status-ok" />
      ) : (
        <Copy
          size={14}
          strokeWidth={1.65}
          aria-hidden="true"
          className={cn(
            'shrink-0 opacity-0 transition-opacity duration-150 motion-reduce:transition-none',
            'group-hover/inline-copy:opacity-100 group-focus-visible/inline-copy:opacity-100',
            'group-hover:opacity-100 group-focus-within:opacity-100',
            '[@media(hover:none)]:opacity-60',
          )}
        />
      )}
      <span className="sr-only" aria-live="polite">
        {copied ? resolvedCopiedLabel : ''}
      </span>
    </button>
  );
}
