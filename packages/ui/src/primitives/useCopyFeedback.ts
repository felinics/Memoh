import { useEffect, useRef, useState } from 'react';

/**
 * Safely writes `text` to the system clipboard and resolves to whether it succeeded.
 */
export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (typeof navigator === 'undefined' || !navigator.clipboard?.writeText) {
    return false;
  }
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

export interface CopyFeedback {
  readonly copied: boolean;
  /**
   * Copies non-empty `text` to the clipboard and activates `copied` for `resetMs` on success.
   */
  readonly copy: (text: string) => Promise<boolean>;
  /** Activates the `copied` indicator for `resetMs` without writing to the clipboard. */
  readonly markCopied: () => void;
  readonly reset: () => void;
}

/**
 * Minimal clipboard copy hook with auto-resetting `copied` feedback and unmount cleanup.
 */
export function useCopyFeedback(resetMs = 1500): CopyFeedback {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current);
        timerRef.current = null;
      }
    };
  }, []);

  function reset() {
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    setCopied(false);
  }

  function markCopied() {
    if (!mountedRef.current) return;
    setCopied(true);
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current);
    }
    timerRef.current = setTimeout(() => {
      timerRef.current = null;
      if (mountedRef.current) {
        setCopied(false);
      }
    }, resetMs);
  }

  async function copy(text: string): Promise<boolean> {
    if (!text) return false;
    const ok = await copyTextToClipboard(text);
    if (ok) {
      markCopied();
    }
    return ok;
  }

  return { copied, copy, markCopied, reset };
}
