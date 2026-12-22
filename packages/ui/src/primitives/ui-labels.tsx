import { createContext, useContext, type ReactNode } from 'react'

export interface UiLabels {
  readonly locale: string
  readonly copyLink: string
  readonly linkCopied?: string
  readonly copied: string
  readonly copy: string
  readonly back: string
  readonly cancel: string
  readonly confirm: string
  readonly loading: string
  readonly searchPlaceholder: string
  readonly emptySearch: string
  readonly pagination: string
  readonly previousPage: string
  readonly nextPage: string
  readonly rowsPerPage: string
  readonly formatPaginationSummary: (start: number, end: number, total: number) => string
  readonly paginationEmpty: string
  readonly resizePanel: string
  readonly resizeSidebar?: string
  readonly showSecret: string
  readonly hideSecret: string
  readonly clear: string
  readonly close: string
  readonly unsavedTitle: string
  readonly unsavedDescription: string
  readonly unsavedConfirm: string
  readonly unsavedCancel: string
  readonly selectDateRange: string
  readonly previousMonth: string
  readonly nextMonth: string
}

export const DEFAULT_UI_LABELS: UiLabels = {
  locale: 'en',
  copyLink: 'Copy link',
  copied: 'Copied',
  copy: 'Copy',
  back: 'Back',
  cancel: 'Cancel',
  confirm: 'Confirm',
  loading: 'Loading',
  searchPlaceholder: 'Search',
  emptySearch: 'No results.',
  pagination: 'Pagination',
  previousPage: 'Previous',
  nextPage: 'Next',
  rowsPerPage: 'Rows per page',
  formatPaginationSummary: (start, end, total) => `Showing ${start}–${end} of ${total}`,
  paginationEmpty: 'Showing 0 of 0',
  resizePanel: 'Resize panel',
  showSecret: 'Show secret',
  hideSecret: 'Hide secret',
  clear: 'Clear',
  close: 'Close',
  unsavedTitle: 'Discard unsaved changes?',
  unsavedDescription: 'You have unsaved changes. Leaving this view will discard them.',
  unsavedConfirm: 'Discard',
  unsavedCancel: 'Keep editing',
  selectDateRange: 'Select date range',
  previousMonth: 'Previous month',
  nextMonth: 'Next month',
}

const UiLabelsContext = createContext<UiLabels>(DEFAULT_UI_LABELS)

export interface UiLabelsProviderProps {
  readonly labels: Partial<UiLabels>
  readonly children: ReactNode
}

/**
 * Provides localized default accessible labels and tooltips for `@memohai/ui`
 * primitives and shells (`SettingsSection`, `PushDrawerShell`, `SecretInput`, `ModalShell`, etc.).
 * Explicit component props always override provider defaults.
 */
export function UiLabelsProvider({ labels, children }: UiLabelsProviderProps) {
  const parent = useContext(UiLabelsContext)
  const merged: UiLabels = {
    locale: labels.locale ?? parent.locale,
    copyLink: labels.copyLink ?? parent.copyLink,
    linkCopied: labels.linkCopied ?? parent.linkCopied,
    copied: labels.copied ?? parent.copied,
    copy: labels.copy ?? parent.copy,
    back: labels.back ?? parent.back,
    cancel: labels.cancel ?? parent.cancel,
    confirm: labels.confirm ?? parent.confirm,
    loading: labels.loading ?? parent.loading,
    searchPlaceholder: labels.searchPlaceholder ?? parent.searchPlaceholder,
    emptySearch: labels.emptySearch ?? parent.emptySearch,
    pagination: labels.pagination ?? parent.pagination,
    previousPage: labels.previousPage ?? parent.previousPage,
    nextPage: labels.nextPage ?? parent.nextPage,
    rowsPerPage: labels.rowsPerPage ?? parent.rowsPerPage,
    formatPaginationSummary: labels.formatPaginationSummary ?? parent.formatPaginationSummary,
    paginationEmpty: labels.paginationEmpty ?? parent.paginationEmpty,
    resizePanel: labels.resizePanel ?? parent.resizePanel,
    resizeSidebar: labels.resizeSidebar ?? parent.resizeSidebar,
    showSecret: labels.showSecret ?? parent.showSecret,
    hideSecret: labels.hideSecret ?? parent.hideSecret,
    clear: labels.clear ?? parent.clear,
    close: labels.close ?? parent.close,
    unsavedTitle: labels.unsavedTitle ?? parent.unsavedTitle,
    unsavedDescription: labels.unsavedDescription ?? parent.unsavedDescription,
    unsavedConfirm: labels.unsavedConfirm ?? parent.unsavedConfirm,
    unsavedCancel: labels.unsavedCancel ?? parent.unsavedCancel,
    selectDateRange: labels.selectDateRange ?? parent.selectDateRange,
    previousMonth: labels.previousMonth ?? parent.previousMonth,
    nextMonth: labels.nextMonth ?? parent.nextMonth,
  }
  return <UiLabelsContext.Provider value={merged}>{children}</UiLabelsContext.Provider>
}

export function useUiLabels(): UiLabels {
  return useContext(UiLabelsContext)
}
