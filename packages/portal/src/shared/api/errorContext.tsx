import { createContext, useContext, useMemo, type ReactNode } from 'react';
import { useLocale, useLocaleStore, type Locale } from '#shared/i18n';
import {
  applyFormApiError,
  describePortalError,
  formatErrorCodeMessage,
  formatErrorMessage,
  type ApplyFormApiErrorOptions,
  type ApplyFormApiErrorResult,
  type DescribedPortalError,
  type PortalErrorCodeResolver,
  type PortalErrorFormatOptions,
} from './errors';

export interface PortalErrorContextValue {
  readonly resolveErrorCode?: PortalErrorCodeResolver;
}

export const PortalErrorContext = createContext<PortalErrorContextValue>({});

export interface PortalErrorProviderProps {
  readonly resolveErrorCode?: PortalErrorCodeResolver;
  readonly children: ReactNode;
}

export function PortalErrorProvider({ resolveErrorCode, children }: PortalErrorProviderProps) {
  const value = useMemo<PortalErrorContextValue>(() => ({ resolveErrorCode }), [resolveErrorCode]);
  return <PortalErrorContext.Provider value={value}>{children}</PortalErrorContext.Provider>;
}

export function usePortalErrorResolver(): PortalErrorCodeResolver | undefined {
  return useContext(PortalErrorContext).resolveErrorCode;
}

function mergeResolvers(
  overrideResolver: PortalErrorCodeResolver | undefined,
  contextResolver: PortalErrorCodeResolver | undefined,
): PortalErrorCodeResolver | undefined {
  if (!overrideResolver) {
    return contextResolver;
  }
  if (!contextResolver) {
    return overrideResolver;
  }
  return (code, apiErr, locale) => overrideResolver(code, apiErr, locale) ?? contextResolver(code, apiErr, locale);
}

export interface PortalErrorFormatter {
  readonly locale: Locale;
  readonly resolveErrorCode: PortalErrorCodeResolver | undefined;
  readonly describeError: (error: unknown, options?: Omit<PortalErrorFormatOptions, 'locale'>) => DescribedPortalError;
  readonly formatError: (
    error: unknown,
    fallback?: string,
    options?: Omit<PortalErrorFormatOptions, 'locale' | 'fallback'>,
  ) => string;
  /** Localizes a bare error code (for example an OAuth callback `?error=` value) with host resolvers applied. */
  readonly formatErrorCode: (
    code: string,
    fallback?: string,
    options?: Omit<PortalErrorFormatOptions, 'locale' | 'fallback'>,
  ) => string;
  readonly applyFormError: <K extends string>(
    error: unknown,
    options: Omit<ApplyFormApiErrorOptions<K>, 'locale'>,
  ) => ApplyFormApiErrorResult;
}

function createPortalErrorFormatter(
  locale: Locale,
  contextResolver: PortalErrorCodeResolver | undefined,
  _catalogVersion: number,
): PortalErrorFormatter {
  return {
    locale,
    resolveErrorCode: contextResolver,
    describeError(error, options) {
      return describePortalError(error, {
        ...options,
        locale,
        resolveErrorCode: mergeResolvers(options?.resolveErrorCode, contextResolver),
      });
    },
    formatError(error, fallback, options) {
      return formatErrorMessage(error, fallback, {
        ...options,
        locale,
        resolveErrorCode: mergeResolvers(options?.resolveErrorCode, contextResolver),
      });
    },
    formatErrorCode(code, fallback, options) {
      return formatErrorCodeMessage(code, fallback, {
        ...options,
        locale,
        resolveErrorCode: mergeResolvers(options?.resolveErrorCode, contextResolver),
      });
    },
    applyFormError<K extends string>(error: unknown, options: Omit<ApplyFormApiErrorOptions<K>, 'locale'>) {
      return applyFormApiError<K>(error, {
        ...options,
        locale,
        resolveErrorCode: mergeResolvers(options.resolveErrorCode, contextResolver),
      });
    },
  };
}

/**
 * Returns locale-reactive error formatting and RHF violation binding helpers
 * pre-wired with any host-provided resolveErrorCode from PortalProviders.
 */
export function usePortalErrorFormatter(): PortalErrorFormatter {
  const { locale } = useLocale();
  const catalogVersion = useLocaleStore((state) => state.catalogVersion);
  const contextResolver = usePortalErrorResolver();

  return useMemo<PortalErrorFormatter>(
    () => createPortalErrorFormatter(locale, contextResolver, catalogVersion),
    [catalogVersion, contextResolver, locale],
  );
}
