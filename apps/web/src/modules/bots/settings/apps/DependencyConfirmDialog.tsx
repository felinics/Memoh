import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  Input,
} from '@memohai/ui'
import { useId, useState, type FormEvent } from 'react'
import {
  dependencyDisplayName,
  formatDependencyVersion,
  validDependencyVersion,
  type DependencyItem,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import type { DependencyConfirmMode } from './app-helpers'

export interface DependencyConfirmDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly mode: DependencyConfirmMode
  readonly item: DependencyItem | null
  readonly loading?: boolean
  readonly confirmLabel?: string
  readonly prerequisites?: readonly string[]
  readonly onConfirm: (version: string) => void
}

export function DependencyConfirmDialog({
  open,
  onOpenChange,
  mode,
  item,
  loading = false,
  confirmLabel = '',
  prerequisites = [],
  onConfirm,
}: DependencyConfirmDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const formId = useId()
  const versionInputId = useId()

  const [prevOpen, setPrevOpen] = useState(open)
  const [version, setVersion] = useState('')
  const [versionError, setVersionError] = useState('')

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setVersion('')
      setVersionError('')
    }
  }

  const name = item ? dependencyDisplayName(item, locale) : ''
  const installedVersion = formatDependencyVersion(item?.installed_version)

  const prerequisiteNames =
    prerequisites.length > 0
      ? new Intl.ListFormat(locale, { type: 'conjunction' }).format(prerequisites)
      : ''

  let title: string
  switch (mode) {
    case 'reinstall':
      title = m.bots_dependencies_confirm_reinstallTitle({ name })
      break
    case 'update':
      title = m.bots_dependencies_confirm_updateTitle({ name })
      break
    default:
      title = m.bots_dependencies_confirm_installTitle({ name })
      break
  }

  let description: string
  switch (mode) {
    case 'reinstall':
      description = m.bots_dependencies_confirm_reinstallDescription({ name })
      break
    case 'update':
      description = m.bots_dependencies_confirm_updateDescription({ from: installedVersion })
      break
    default:
      description = m.bots_dependencies_confirm_installDescription({ name })
      break
  }

  let confirmText = confirmLabel
  if (!confirmText) {
    switch (mode) {
      case 'reinstall':
        confirmText = m.bots_dependencies_action_reinstall()
        break
      case 'update':
        confirmText = m.bots_dependencies_confirm_updateConfirm()
        break
      default:
        confirmText = m.bots_dependencies_confirm_installConfirm()
        break
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && loading) return
    onOpenChange(nextOpen)
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (loading) return
    const trimmed = version.trim()
    if (!validDependencyVersion(trimmed)) {
      setVersionError(m.bots_dependencies_confirm_versionInvalid())
      return
    }
    setVersionError('')
    onConfirm(trimmed)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent showClose>
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{title}</DialogTitle>
          <DialogDescription className="break-words">{description}</DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0 space-y-4">
          {prerequisites.length > 0 && (
            <p className="text-[13px] leading-relaxed break-words text-ink-2">
              {m.bots_dependencies_confirm_prerequisites({ names: prerequisiteNames })}
            </p>
          )}

          <form id={formId} onSubmit={handleSubmit}>
            <FieldStack
              label={m.bots_dependencies_confirm_version()}
              htmlFor={versionInputId}
              help={m.bots_dependencies_confirm_versionHelp()}
              error={versionError || undefined}
            >
              <Input
                id={versionInputId}
                value={version}
                onChange={(event) => {
                  const next = event.target.value
                  setVersion(next)
                  if (versionError && validDependencyVersion(next.trim())) {
                    setVersionError('')
                  }
                }}
                invalid={Boolean(versionError)}
                className="font-mono"
                placeholder={m.bots_dependencies_confirm_versionPlaceholder()}
                autoComplete="off"
                spellCheck={false}
                disabled={loading}
              />
            </FieldStack>
          </form>
        </DialogBody>

        <DialogFooter>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            disabled={loading}
            onClick={() => handleOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          <Button form={formId} type="submit" variant="primary" size="sm" loading={loading}>
            {confirmText}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
