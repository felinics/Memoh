import type { GetSiteMetaResponse } from '@memoh/api-sdk';
import {
  DialogBackdrop,
  DialogDescription,
  DialogPopup,
  DialogPortal,
  DialogRoot,
  DialogTitle,
  DialogViewport,
  IconButton,
  cn,
} from '@memoh/ui';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { X } from 'lucide-react';
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
  type RefObject,
} from 'react';
import { siteClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  portalCaptchaRuntime,
  type CaptchaAdapter,
  type CaptchaAdapterRegistry,
  type CaptchaRuntime,
} from '#shared/captcha';
import { getActiveLocale, useMessages } from '#shared/i18n';
import { useThemeStore, type ThemeMode } from '#shared/theme/colorMode';

const useIsomorphicLayoutEffect = typeof window !== 'undefined' ? useLayoutEffect : useEffect;

function usePassiveQuerySnapshot<T>(queryClient: QueryClient, getSnapshot: () => T): T {
  const subscribe = useCallback(
    (onStoreChange: () => void) =>
      queryClient.getQueryCache().subscribe((event) => {
        if (event.type === 'updated' || event.type === 'removed') {
          onStoreChange();
        }
      }),
    [queryClient],
  );
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
}

function toAdapterMap(adapters: CaptchaAdapterRegistry | undefined): ReadonlyMap<string, CaptchaAdapter> {
  const map = new Map<string, CaptchaAdapter>();
  if (!adapters) {
    return map;
  }
  for (const [providerId, adapter] of Object.entries(adapters)) {
    if (adapter && typeof adapter.execute === 'function') {
      map.set(providerId, adapter);
    }
  }
  return map;
}

function readEffectiveThemeMode(): ThemeMode {
  const state = useThemeStore.getState();
  return state.followSystemOnly ? 'system' : state.mode;
}

interface CaptchaChallengeDialogProps {
  readonly open: boolean;
  readonly onDismiss: () => void;
  readonly containerRef: RefObject<HTMLDivElement | null>;
}

/**
 * Silent-first challenge overlay that keeps the provider container permanently mounted in place
 * across hidden and visible transitions so interactive iframes never reload due to DOM reparenting.
 */
function CaptchaChallengeDialog({ open, onDismiss, containerRef }: CaptchaChallengeDialogProps) {
  const m = useMessages();

  return (
    <DialogRoot
      open={open}
      onOpenChange={(nextOpen) => {
        if (!nextOpen) {
          onDismiss();
        }
      }}
    >
      <DialogPortal keepMounted>
        <DialogBackdrop
          forceRender
          className={cn('ui-dialog-backdrop fixed inset-0 z-50 bg-scrim', !open && 'pointer-events-none opacity-0')}
        />
        <DialogViewport
          hidden={false}
          inert={!open}
          data-slot="dialog-viewport"
          className={cn(
            'fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex items-center justify-center overflow-y-auto p-4',
            !open && 'pointer-events-none invisible opacity-0',
          )}
        >
          <DialogPopup
            hidden={false}
            aria-hidden={!open || undefined}
            data-testid="captcha-challenge-dialog"
            className={cn(
              'surface-neutral-scope ui-dialog-popup relative flex w-full max-w-[380px] flex-col rounded-dialog border border-menu-border bg-dialog p-5 text-ink shadow-[var(--dialog-shadow)] outline-none',
              !open && 'pointer-events-none invisible opacity-0',
            )}
          >
            <div data-slot="dialog-header" className="mb-4 flex shrink-0 flex-col gap-1.5 pr-7">
              <DialogTitle data-sentry-unmask="">{m.captcha_dialogTitle()}</DialogTitle>
              <DialogDescription data-sentry-unmask="">{m.captcha_dialogDesc()}</DialogDescription>
            </div>
            <IconButton
              label={m.common_close()}
              size="sm"
              onClick={onDismiss}
              className="absolute top-4 right-3.5 z-10 max-md:top-3 max-md:right-3 max-md:size-8"
            >
              <X className="size-4" strokeWidth={1.65} aria-hidden="true" />
            </IconButton>
            <div
              ref={containerRef}
              data-testid="captcha-challenge-container"
              className="flex min-h-[68px] w-full items-center justify-center"
            />
          </DialogPopup>
        </DialogViewport>
      </DialogPortal>
    </DialogRoot>
  );
}

export interface PortalCaptchaProviderProps {
  /** Optional host-registered captcha adapters keyed by wire provider identifier. */
  readonly adapters?: CaptchaAdapterRegistry;
  /** Optional runtime instance override for isolated unit tests. */
  readonly runtime?: CaptchaRuntime;
  readonly children: ReactNode;
}

/**
 * Global captcha host mounted inside PortalProviders alongside StepUpProvider.
 * Syncs GetSiteMeta.captcha passively from the query cache and provides the silent-first interactive
 * dialog host for the global Connect transport captcha interceptor. When no adapters are registered
 * (standalone OSS default), renders children directly with zero overlay DOM nodes.
 */
export function PortalCaptchaProvider({
  adapters,
  runtime = portalCaptchaRuntime,
  children,
}: PortalCaptchaProviderProps) {
  const queryClient = useQueryClient();
  const adapterMap = useMemo(() => toAdapterMap(adapters), [adapters]);
  const hasAdapters = adapterMap.size > 0;

  const [interactiveOpen, setInteractiveOpen] = useState(false);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const activeDismissRef = useRef<(() => void) | null>(null);

  const getSiteMeta = useCallback(
    () => queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta),
    [queryClient],
  );
  const siteMeta = usePassiveQuerySnapshot(queryClient, getSiteMeta);

  const refreshSiteMeta = useCallback(async () => {
    const data = await queryClient.fetchQuery({
      queryKey: portalQueryKeys.siteMeta,
      queryFn: () => siteClient.getSiteMeta({}),
      staleTime: 0,
    });
    if (!data) {
      throw new Error('Site metadata response is unavailable');
    }
    return data.captcha ?? null;
  }, [queryClient]);

  const handleDismiss = useCallback(() => {
    setInteractiveOpen(false);
    activeDismissRef.current?.();
  }, []);

  useIsomorphicLayoutEffect(() => {
    if (!hasAdapters) {
      runtime.setHost(null);
      return undefined;
    }

    runtime.setHost({
      adapters: adapterMap,
      getContainer: () => containerRef.current,
      getLocale: getActiveLocale,
      getTheme: readEffectiveThemeMode,
      setInteractiveOpen,
      setActiveDismissHandler(handler) {
        activeDismissRef.current = handler;
      },
      refreshSiteMeta,
    });

    return () => {
      activeDismissRef.current = null;
      setInteractiveOpen(false);
      runtime.setHost(null);
      for (const adapter of adapterMap.values()) {
        try {
          adapter.dispose?.();
        } catch {
          // Ignore third-party adapter teardown errors on unmount.
        }
      }
    };
  }, [adapterMap, hasAdapters, refreshSiteMeta, runtime]);

  useIsomorphicLayoutEffect(() => {
    runtime.setSiteMetaCaptcha(siteMeta?.captcha ?? null);
  }, [runtime, siteMeta?.captcha]);

  return (
    <>
      {children}
      {hasAdapters && (
        <CaptchaChallengeDialog open={interactiveOpen} onDismiss={handleDismiss} containerRef={containerRef} />
      )}
    </>
  );
}
