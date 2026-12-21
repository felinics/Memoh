import { Check, Copy } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { cn } from './cn';
import { useUiLabels } from './ui-labels';

export interface CopyButtonProps {
  readonly value: string;
  readonly copyLabel?: string;
  readonly copiedLabel?: string;
  readonly className?: string;
}

export function CopyButton({ value, copyLabel, copiedLabel, className }: CopyButtonProps) {
  const labels = useUiLabels();
  const resolvedCopyLabel = copyLabel ?? labels.copy;
  const resolvedCopiedLabel = copiedLabel ?? labels.copied;
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(
    () => () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
    },
    [],
  );

  async function handleCopy() {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
      timerRef.current = window.setTimeout(() => setCopied(false), 1800);
    } catch {
      // Silently skip when the browser clipboard API is unavailable.
    }
  }

  const activeLabel = copied ? resolvedCopiedLabel : resolvedCopyLabel;

  return (
    <button
      type="button"
      onClick={() => void handleCopy()}
      aria-label={activeLabel}
      title={activeLabel}
      className={cn(
        'inline-flex h-7 cursor-pointer items-center gap-1 rounded-[var(--radius-sm)] px-2 text-[12px] leading-4 text-ink-2 transition-colors hover:bg-hover hover:text-ink',
        className,
      )}
    >
      {copied ? (
        <Check className="size-3.5 text-status-ok" aria-hidden="true" />
      ) : (
        <Copy className="size-3.5" aria-hidden="true" />
      )}
      <span>{activeLabel}</span>
    </button>
  );
}
