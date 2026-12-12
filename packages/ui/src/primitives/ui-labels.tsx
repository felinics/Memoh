import { createContext, useContext, type ReactNode } from 'react';

export interface UiLabels {
  readonly locale: string;
  readonly copy: string;
  readonly copied: string;
  readonly close: string;
  readonly cancel: string;
  readonly confirm: string;
  readonly navigation: string;
  readonly settings: string;
  readonly loading: string;
  readonly pagination: string;
  readonly previousPage: string;
  readonly nextPage: string;
  readonly showSecret: string;
  readonly hideSecret: string;
  readonly back: string;
  readonly clear: string;
  readonly searchPlaceholder: string;
  readonly emptySearch: string;
}

export const DEFAULT_UI_LABELS: UiLabels = {
  locale: 'en-US',
  copy: 'Copy',
  copied: 'Copied',
  close: 'Close',
  cancel: 'Cancel',
  confirm: 'Confirm',
  navigation: 'Navigation',
  settings: 'Settings',
  loading: 'Loading',
  pagination: 'Pagination',
  previousPage: 'Previous',
  nextPage: 'Next',
  showSecret: 'Show secret',
  hideSecret: 'Hide secret',
  back: 'Back',
  clear: 'Clear',
  searchPlaceholder: 'Search',
  emptySearch: 'No results.',
};

const UiLabelsContext = createContext<UiLabels>(DEFAULT_UI_LABELS);

export interface UiLabelsProviderProps {
  readonly labels: Partial<UiLabels>;
  readonly children: ReactNode;
}

function mergeUiLabels(parent: UiLabels, labels: Partial<UiLabels>): UiLabels {
  return {
    locale: labels.locale ?? parent.locale,
    copy: labels.copy ?? parent.copy,
    copied: labels.copied ?? parent.copied,
    close: labels.close ?? parent.close,
    cancel: labels.cancel ?? parent.cancel,
    confirm: labels.confirm ?? parent.confirm,
    navigation: labels.navigation ?? parent.navigation,
    settings: labels.settings ?? parent.settings,
    loading: labels.loading ?? parent.loading,
    pagination: labels.pagination ?? parent.pagination,
    previousPage: labels.previousPage ?? parent.previousPage,
    nextPage: labels.nextPage ?? parent.nextPage,
    showSecret: labels.showSecret ?? parent.showSecret,
    hideSecret: labels.hideSecret ?? parent.hideSecret,
    back: labels.back ?? parent.back,
    clear: labels.clear ?? parent.clear,
    searchPlaceholder: labels.searchPlaceholder ?? parent.searchPlaceholder,
    emptySearch: labels.emptySearch ?? parent.emptySearch,
  };
}

/**
 * Provides localized default accessible labels for @memoh/ui primitives and shells
 * without coupling UI components to an i18n runtime. Explicit component props always win.
 */
export function UiLabelsProvider({ labels, children }: UiLabelsProviderProps) {
  const parent = useContext(UiLabelsContext);
  const merged = mergeUiLabels(parent, labels);
  return <UiLabelsContext value={merged}>{children}</UiLabelsContext>;
}

export function useUiLabels(): UiLabels {
  return useContext(UiLabelsContext);
}
