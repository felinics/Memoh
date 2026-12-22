import { IconButton, InlineInput, SettingsRow, SettingsSection, TargetScope } from '@memohai/ui'
import { Check, Pencil, X } from 'lucide-react'
import { useRef, useState } from 'react'
import { useMessages } from '@/infra/i18n'
import { AvatarEditor } from '@/shared/avatar-editor'

export interface ProfileIdentityCardProps {
  readonly avatarUrl: string
  readonly displayName: string
  readonly username: string
  readonly email?: string
  readonly fallback: string
  readonly readonly?: boolean
  readonly onSaveAvatar: (nextUrl: string) => Promise<boolean>
  readonly onSaveDisplayName: (nextName: string) => Promise<boolean>
}

export function ProfileIdentityCard({
  avatarUrl,
  displayName,
  username,
  email,
  fallback,
  readonly = false,
  onSaveAvatar,
  onSaveDisplayName,
}: ProfileIdentityCardProps) {
  const m = useMessages()
  const [editingName, setEditingName] = useState<string | null>(null)
  const [savingName, setSavingName] = useState(false)
  const inputRef = useRef<HTMLInputElement>(null)

  const subtitleParts = [username, email]
    .map((part) => part?.trim() ?? '')
    .filter((part, idx, arr) => Boolean(part) && arr.indexOf(part) === idx)
  const subtitle = subtitleParts.join(', ')

  async function handleCommit(nextValue: string) {
    if (savingName) return
    // InlineInput settles on blur or Enter. A failed save needs a new
    // input with the attempted value so the user can correct it and retry.
    setEditingName(null)
    setSavingName(true)
    const saved = await onSaveDisplayName(nextValue.trim())
    if (!saved) setEditingName(nextValue)
    setSavingName(false)
  }

  function handleCancel() {
    setEditingName(null)
  }

  return (
    <TargetScope prefix="settings.account">
      <SettingsSection target="profile-identity">
      <SettingsRow summary>
        <div className="flex min-w-0 flex-1 items-center gap-4">
          <AvatarEditor
            value={avatarUrl}
            fallback={fallback}
            label={m.settings_avatarUrl()}
            size="xl"
            shape="circle"
            disabled={readonly}
            onSave={onSaveAvatar}
          />

          <div className="min-w-0 flex-1">
            <div className="flex h-8 items-center gap-1.5">
              {editingName !== null ? (
                <>
                  <div
                    className="flex max-w-64 min-w-0 flex-1 max-md:max-w-none"
                    onKeyDown={(event) => {
                      if (event.key === 'Escape' && event.defaultPrevented) event.stopPropagation()
                    }}
                  >
                    <InlineInput
                      ref={inputRef}
                      defaultValue={editingName}
                      allowEmpty
                      selectOnMount
                      aria-label={m.settings_displayName()}
                      variant="field"
                      placeholder={username || m.settings_displayName()}
                      onCommit={handleCommit}
                      onCancel={handleCancel}
                    />
                  </div>
                  <IconButton
                    label={m.common_confirm()}
                    size="sm"
                    className="max-md:size-9"
                    onMouseDown={(event) => event.preventDefault()}
                    onClick={() => handleCommit(inputRef.current?.value ?? displayName)}
                  >
                    <Check size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                  <IconButton
                    label={m.common_cancel()}
                    size="sm"
                    quiet
                    className="max-md:size-9"
                    onMouseDown={(event) => event.preventDefault()}
                    onClick={handleCancel}
                  >
                    <X size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                </>
              ) : (
                <>
                  <span className="truncate text-[14.5px] font-medium text-ink">
                    {displayName || username || fallback}
                  </span>
                  {!readonly && (
                    <IconButton
                      label={m.common_edit()}
                      size="sm"
                      quiet
                      className="shrink-0 opacity-0 transition-opacity group-hover/row:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100 max-md:size-9"
                      disabled={savingName}
                      onClick={() => setEditingName(displayName)}
                    >
                      <Pencil size={13} strokeWidth={1.65} aria-hidden="true" />
                    </IconButton>
                  )}
                </>
              )}
            </div>

            {subtitle && (
              <p className="mt-0.5 truncate text-[12.5px] text-ink-3 select-text">{subtitle}</p>
            )}
          </div>
        </div>
      </SettingsRow>
      </SettingsSection>
    </TargetScope>
  )
}
