import {
  GroupedCard,
  Button,
  Checkbox,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@memohai/ui'
import { useState } from 'react'
import {
  appDependencyUpdates,
  appDisplayName,
  appKey,
  appUpdateAvailable,
  dependencyDisplayName,
  formatDependencyVersion,
  type AppItem,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'

export interface AppUpdateChoice {
  readonly release: boolean
  readonly dependencies: string[]
}

interface UpdateCandidate {
  readonly key: string
  readonly label: string
  readonly from: string
  readonly to: string
}

export interface AppUpdateDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly item: AppItem | null
  readonly onConfirm: (choice: AppUpdateChoice) => void
}

const RELEASE_KEY = 'release'

export function AppUpdateDialog({
  open,
  onOpenChange,
  item,
  onConfirm,
}: AppUpdateDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const displayItem = useRetainedValue(item, open)

  const name = displayItem ? appDisplayName(displayItem, locale) : ''
  const candidates: UpdateCandidate[] = []
  if (displayItem) {
    if (appUpdateAvailable(displayItem)) {
      candidates.push({
        key: RELEASE_KEY,
        label: m.apps_update_release(),
        from: displayItem.version || '',
        to: displayItem.available_version || displayItem.available_revision?.slice(0, 8) || '',
      })
    }
    for (const dep of appDependencyUpdates(displayItem)) {
      if (!dep.id || !dep.dependency) continue
      candidates.push({
        key: `dep:${dep.id}`,
        label: dependencyDisplayName(dep.dependency, locale),
        from: formatDependencyVersion(dep.dependency.installed_version),
        to: formatDependencyVersion(dep.dependency.latest_version),
      })
    }
  }

  const sessionKey = `${open ? '1' : '0'}:${displayItem ? appKey(displayItem) : ''}:${candidates.map((c) => c.key).join(',')}`
  const [prevSessionKey, setPrevSessionKey] = useState(sessionKey)
  const [selected, setSelected] = useState<ReadonlySet<string>>(
    () => new Set(candidates.map((candidate) => candidate.key)),
  )

  if (sessionKey !== prevSessionKey) {
    setPrevSessionKey(sessionKey)
    if (open) {
      setSelected(new Set(candidates.map((candidate) => candidate.key)))
    }
  }

  function handleToggle(key: string, checked: boolean) {
    setSelected((prev) => {
      const next = new Set(prev)
      if (checked) next.add(key)
      else next.delete(key)
      return next
    })
  }

  const selectedCount = candidates.filter((candidate) => selected.has(candidate.key)).length

  function handleConfirm() {
    onConfirm({
      release: selected.has(RELEASE_KEY),
      dependencies: candidates
        .filter((candidate) => candidate.key !== RELEASE_KEY && selected.has(candidate.key))
        .map((candidate) => candidate.key.slice('dep:'.length)),
    })
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent showClose>
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{m.apps_update_title({ name })}</DialogTitle>
          <DialogDescription className="break-words">
            {m.apps_update_description()}
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0">
          {candidates.length === 0 ? (
            <p className="text-[13px] text-ink-3">{m.apps_update_none()}</p>
          ) : (
            <GroupedCard as="ul" dividerInset="0.875rem">
              {candidates.map((candidate) => (
                <li key={candidate.key}>
                  <Checkbox
                    checked={selected.has(candidate.key)}
                    onCheckedChange={(checked) => handleToggle(candidate.key, checked)}
                    labelClassName="flex w-full px-3.5 py-3"
                    label={
                      <span className="flex min-w-0 flex-wrap justify-between gap-x-3 gap-y-1">
                        <span className="min-w-0 break-words">{candidate.label}</span>
                        <span className="text-ink-2 tabular-nums [overflow-wrap:anywhere]">
                          {candidate.from && candidate.to
                            ? `${candidate.from} → ${candidate.to}`
                            : candidate.to || candidate.from}
                        </span>
                      </span>
                    }
                  />
                </li>
              ))}
            </GroupedCard>
          )}
        </DialogBody>

        <DialogFooter>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => onOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="button"
            variant="primary"
            size="sm"
            disabled={selectedCount === 0}
            onClick={handleConfirm}
          >
            {m.apps_update_confirm({ count: selectedCount })}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
