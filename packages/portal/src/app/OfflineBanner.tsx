import { onlineManager } from '@tanstack/react-query';
import { WifiOff } from 'lucide-react';
import { useSyncExternalStore } from 'react';
import { useMessages } from '#shared/i18n';

function subscribeOnline(onStoreChange: () => void): () => void {
  return onlineManager.subscribe(onStoreChange);
}

function getOnlineSnapshot(): boolean {
  return onlineManager.isOnline();
}

function getServerSnapshot(): boolean {
  return true;
}

/**
 * Non-blocking offline indicator synchronized with TanStack Query's onlineManager.
 */
export function OfflineBanner() {
  const m = useMessages();
  const isOnline = useSyncExternalStore(subscribeOnline, getOnlineSnapshot, getServerSnapshot);

  if (isOnline) {
    return null;
  }

  return (
    <output
      aria-live="polite"
      className="flex shrink-0 items-center justify-center gap-2 border-b border-status-warning/35 bg-status-warning/12 px-4 py-2 text-[12.5px] font-medium text-ink"
    >
      <WifiOff size={14} className="shrink-0 text-status-warning" aria-hidden="true" />
      <span data-sentry-unmask="">{m.error_offlineBanner()}</span>
    </output>
  );
}
