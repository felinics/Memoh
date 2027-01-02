import {
  AlertDialog,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Button,
} from '@memohai/ui'
import { useState, type ReactNode } from 'react'
import { useLocale, useMessages } from '@/infra/i18n'

export type AgreementDocument = { type: string; version: string; url: string }

function hasAsciiControlChars(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index)
    if (code <= 0x1f || code === 0x7f) return true
  }
  return false
}

export function isSafeLegalDocumentUrl(raw: string | null | undefined): boolean {
  if (!raw) return false
  const trimmed = raw.trim()
  if (!trimmed || hasAsciiControlChars(trimmed) || trimmed.includes('\\')) return false
  if (trimmed.startsWith('/')) {
    if (trimmed.startsWith('//')) return false
    try {
      return new URL(trimmed, 'https://memoh.local').origin === 'https://memoh.local'
    } catch {
      return false
    }
  }
  try {
    const protocol = new URL(trimmed).protocol
    return protocol === 'https:' || protocol === 'http:'
  } catch {
    return false
  }
}

export function SignupConsentDialog({
  open,
  documents,
  loadError,
  busy,
  onRetry,
  cancel,
  accept,
}: {
  open: boolean
  documents: readonly AgreementDocument[]
  loading?: boolean
  loadError?: boolean
  busy: boolean
  onRetry: () => void
  cancel: () => void | Promise<void>
  accept: () => void
}) {
  const m = useMessages()
  const { locale } = useLocale()
  const [canceling, setCanceling] = useState(false)

  const labels: Record<string, string> = {
    terms_of_service: m.auth_legalDocTypes_terms_of_service(),
    terms: m.auth_legalDocTypes_terms_of_service(),
    acceptable_use_policy: m.auth_legalDocTypes_acceptable_use_policy(),
    privacy_policy: m.auth_legalDocTypes_privacy_policy(),
    privacy: m.auth_legalDocTypes_privacy_policy(),
    data_processing_addendum: m.auth_legalDocTypes_data_processing_addendum(),
    cookie_policy: m.auth_legalDocTypes_cookie_policy(),
  }

  function labelFor(type: string): string {
    const normalized = type.trim().toLowerCase()
    return labels[normalized] || normalized
      .split(/[_-]+/)
      .filter(Boolean)
      .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
      .join(' ')
  }

  async function handleDisagree() {
    if (busy || canceling) return
    setCanceling(true)
    try {
      await cancel()
    } catch {
      // Caller surfaces the API error toast and keeps the dialog open.
    } finally {
      setCanceling(false)
    }
  }

  const safe = documents.every((doc) => isSafeLegalDocumentUrl(doc.url))
  const zh = locale.startsWith('zh')
  const ja = locale.startsWith('ja')
  const openMark = zh ? '《' : ja ? '「' : ''
  const closeMark = zh ? '》' : ja ? '」' : ''

  function separator(index: number): string {
    const isLastBeforeEnd = index === documents.length - 2
    if (zh) return isLastBeforeEnd ? m.auth_consentSeparatorLast() : '、'
    if (ja) return '、'
    if (isLastBeforeEnd) return documents.length > 2 ? ', and ' : ' and '
    return ', '
  }

  const inlineLinks: ReactNode[] = []
  documents.forEach((doc, index) => {
    const href = isSafeLegalDocumentUrl(doc.url) ? doc.url.trim() : null
    const text = `${openMark}${labelFor(doc.type)}${closeMark}`
    inlineLinks.push(href ? (
      <a
        key={`${doc.type}:${doc.version}`}
        href={href}
        target="_blank"
        rel="noopener noreferrer"
        className="font-medium text-accent underline decoration-accent/45 underline-offset-[3px] transition-colors hover:decoration-accent"
      >
        {text}
      </a>
    ) : (
      <span key={`${doc.type}:${doc.version}`} className="font-medium text-ink">{text}</span>
    ))
    if (index < documents.length - 1) inlineLinks.push(separator(index))
  })

  return (
    <AlertDialog
      open={open}
      onOpenChange={(nextOpen) => {
        if (!nextOpen && !busy && !canceling) void handleDisagree()
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{m.auth_consentWelcomeTitle()}</AlertDialogTitle>
          {loadError ? (
            <AlertDialogDescription>
              {m.auth_registerFailed()}
              <button type="button" className="ml-2 underline" onClick={onRetry}>{m.common_retry()}</button>
            </AlertDialogDescription>
          ) : (
            <AlertDialogDescription>
              {m.auth_consentInlineBefore()}
              {inlineLinks}
              {m.auth_consentInlineAfter()}
            </AlertDialogDescription>
          )}
        </AlertDialogHeader>
        <AlertDialogFooter>
          <Button
            variant="secondary"
            loading={canceling}
            disabled={busy || canceling}
            onClick={() => void handleDisagree()}
          >
            {m.auth_consentDisagree()}
          </Button>
          <Button
            variant="primary"
            loading={busy}
            disabled={busy || canceling || loadError || !safe || documents.length === 0}
            onClick={accept}
          >
            {m.auth_consentAgree()}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}
