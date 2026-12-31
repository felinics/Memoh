import {
  Avatar,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  cn,
  type AvatarProps,
} from '@memohai/ui'
import { Pencil, X } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { imageUrl, useAvatarPreview } from './useAvatarPreview'

export interface AvatarEditDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  /** Current avatar URL; empty string represents no custom avatar. */
  readonly value: string
  /** Fallback text/initials shown when URL is empty or broken. */
  readonly fallback: string
  readonly title: string
  readonly description?: string
  readonly placeholder?: string
  readonly shape?: 'circle' | 'square'
  /** Optional custom preview renderer (e.g. `BotAvatar` blob preview). */
  readonly renderPreview?: (draftUrl: string) => ReactNode
  /**
   * Called when user clicks Confirm (explicitly receives `''` when cleared).
   * Return `false` to keep the dialog open (e.g. after reporting a save error).
   */
  readonly onConfirm: (nextUrl: string) => Promise<boolean | void> | boolean | void
  readonly disabled?: boolean
}

export function AvatarEditDialog({
  open,
  onOpenChange,
  value,
  fallback,
  title,
  description,
  placeholder,
  shape = 'circle',
  renderPreview,
  onConfirm,
  disabled = false,
}: AvatarEditDialogProps) {
  const m = useMessages()
  const native = useNativePanel()
  const [draft, setDraft] = useState(value)
  const preview = useAvatarPreview(native && open ? draft : '', true)
  const trimmedDraft = draft.trim()
  const validUrl = imageUrl(trimmedDraft)
  const invalid = Boolean(trimmedDraft && !validUrl)
  const [prevOpen, setPrevOpen] = useState(open)
  const [saving, setSaving] = useState(false)

  // Seed draft only when opening so background refetches never clobber an active edit.
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setDraft(value)
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    if (saving) return
    onOpenChange(nextOpen)
  }

  async function handleConfirm() {
    if (disabled || saving || invalid) return
    const nextValue = draft.trim()
    setSaving(true)
    try {
      const result = await onConfirm(nextValue)
      if (result === false) return
      onOpenChange(false)
    } finally {
      setSaving(false)
    }
  }

  if (native) {
    return open ? (
      <NativePanel
        name="avatar"
        title={title}
        onBack={() => handleOpenChange(false)}
        groups={[settings.group(undefined,
          preview.image ? settings.image(fallback, preview.image, 104) : null,
          settings.field('url', title, draft, setDraft, {
            hint: placeholder ?? m.bots_avatarUrlPlaceholder(),
            description: preview.invalid ? m.settings_avatarInvalidUrl()
              : preview.failed ? m.settings_avatarPreviewFailed() : description,
            format: 'url', disabled: saving || disabled,
          }),
          Boolean(trimmedDraft) && settings.action('clear', m.common_clear(), () => setDraft(''), { disabled: saving || disabled }),
          settings.action('save', m.common_confirm(), handleConfirm, {
            disabled: saving || disabled || preview.invalid, tone: 'primary',
          }),
        )]}
      />
    ) : null
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          {description && <DialogDescription>{description}</DialogDescription>}
        </DialogHeader>

        <form
          className="mt-4 flex items-center gap-4"
          onSubmit={(event) => {
            event.preventDefault()
            void handleConfirm()
          }}
        >
          <div className="shrink-0">
            {renderPreview ? (
              renderPreview(trimmedDraft)
            ) : (
              <Avatar
              src={validUrl || null}
                name={fallback}
                alt={fallback}
                size="xl"
                shape={shape}
              />
            )}
          </div>
          <div className="min-w-0 flex-1">
            <Input
              type="url"
              value={draft}
              disabled={saving || disabled}
              placeholder={placeholder ?? m.bots_avatarUrlPlaceholder()}
              aria-label={title}
              onChange={(event) => setDraft(event.target.value)}
              // Removing the trailing slot replaces the input and drops focus on the first keystroke.
              trailing={
                <button
                  type="button"
                  hidden={!draft}
                  disabled={saving || disabled}
                  aria-label={m.common_clear()}
                  onClick={() => setDraft('')}
                  className="grid size-5 place-items-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover disabled:pointer-events-none"
                >
                  <X size={12.5} strokeWidth={1.75} aria-hidden="true" />
                </button>
              }
            />
            {invalid && <p role="alert" className="mt-1 text-[13px] text-danger">{m.settings_avatarInvalidUrl()}</p>}
          </div>
        </form>

        <DialogFooter className="justify-between">
          <div>
            {(trimmedDraft || value.trim()) && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={saving || disabled || !draft}
                onClick={() => setDraft('')}
              >
                {m.common_clear()}
              </Button>
            )}
          </div>
          <div className="flex items-center gap-2">
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={saving}
              onClick={() => handleOpenChange(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="button"
              variant="primary"
              size="sm"
            disabled={disabled || saving || invalid}
              loading={saving}
              onClick={() => {
                void handleConfirm()
              }}
            >
              {m.common_confirm()}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export interface AvatarEditorProps {
  /** Current avatar URL; empty string renders fallback initials. */
  readonly value: string
  /** Called after confirmation (or after `onSave` succeeds). Explicitly passes `''` when cleared. */
  readonly onValueChange?: (value: string) => void
  /**
   * Optional async persistence callback. Return `false` after reporting an error to
   * keep the dialog open with the user's draft intact.
   */
  readonly onSave?: (value: string) => Promise<boolean | void> | boolean | void
  /** Initials or name used for fallback avatar display. */
  readonly fallback: string
  /** Accessible label for the trigger button and title of the edit dialog. */
  readonly label: string
  readonly description?: string
  readonly placeholder?: string
  /** People/Bots use `'circle'`, Teams use `'square'`. */
  readonly shape?: 'circle' | 'square'
  readonly size?: AvatarProps['size']
  /** Optional custom avatar renderer for both trigger and live dialog preview (e.g. `BotAvatar`). */
  readonly renderAvatar?: (url: string) => ReactNode
  readonly disabled?: boolean
  readonly className?: string
}

export function AvatarEditor({
  value,
  onValueChange,
  onSave,
  fallback,
  label,
  description,
  placeholder,
  shape = 'circle',
  size = 'xl',
  renderAvatar,
  disabled = false,
  className,
}: AvatarEditorProps) {
  const [open, setOpen] = useState(false)
  const radiusClass = shape === 'circle' ? 'rounded-full' : 'rounded-xl'

  async function handleConfirm(nextUrl: string): Promise<boolean | void> {
    if (onSave) {
      const ok = await onSave(nextUrl)
      if (ok === false) return false
    }
    onValueChange?.(nextUrl)
    return true
  }

  return (
    <>
      <button
        type="button"
        disabled={disabled}
        aria-label={label}
        onClick={() => {
          if (!disabled) setOpen(true)
        }}
        className={cn(
          'group/avatar relative inline-flex shrink-0 outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page',
          radiusClass,
          disabled ? 'cursor-default' : 'cursor-pointer',
          className,
        )}
      >
        {renderAvatar ? (
          renderAvatar(value)
        ) : (
          <Avatar
            src={value || null}
            name={fallback}
            alt={fallback}
            size={size}
            shape={shape}
          />
        )}
        {!disabled && (
          <span
            aria-hidden="true"
            className={cn(
              'absolute inset-0 flex items-center justify-center bg-scrim opacity-0 transition-opacity duration-150 group-hover/avatar:opacity-100 group-focus-visible/avatar:opacity-100',
              radiusClass,
            )}
          >
            <Pencil size={16} strokeWidth={1.75} className="text-scrim-ink" aria-hidden="true" />
          </span>
        )}
      </button>

      <AvatarEditDialog
        open={open}
        onOpenChange={setOpen}
        value={value}
        fallback={fallback}
        title={label}
        description={description}
        placeholder={placeholder}
        shape={shape}
        renderPreview={renderAvatar}
        onConfirm={handleConfirm}
        disabled={disabled}
      />
    </>
  )
}
