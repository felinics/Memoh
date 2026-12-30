import { useRef, useState } from 'react'
import {
  Button,
  ConfirmPopover,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  Input,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import { Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { useClearBotScheduleLogsMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export interface BotDangerZoneProps {
  readonly botId: string
  readonly teamId: string
  readonly botName: string
  readonly deleteLoading: boolean
  readonly onDelete: () => Promise<boolean>
}

const actionClass = 'h-[52px] w-full rounded-card bg-danger/10 font-medium text-danger hover:bg-danger/15 hover:text-danger active:bg-danger/20 md:h-[56px] md:justify-start md:gap-3 md:inset-ring md:inset-ring-card-border md:bg-surface md:px-3.5 md:text-[14px] md:font-normal'

export function BotDangerZone({ botId, teamId, botName, deleteLoading, onDelete }: BotDangerZoneProps) {
  const m = useMessages()
  const clearLogs = useClearBotScheduleLogsMutation()
  const submitting = useRef(false)
  const [dialogOpen, setDialogOpen] = useState(false)
  const [confirmText, setConfirmText] = useState('')

  // Exact match: case-sensitive and no trimming, matching 1.0 safety contract.
  const canDelete = botName.length > 0 && confirmText === botName

  function handleOpenChange(nextOpen: boolean) {
    if (submitting.current || deleteLoading) return
    setDialogOpen(nextOpen)
    if (!nextOpen) {
      setConfirmText('')
    }
  }

  async function handleSubmit() {
    if (!canDelete || submitting.current || deleteLoading) return
    submitting.current = true
    try {
      if (!(await onDelete())) return
      setDialogOpen(false)
      setConfirmText('')
    } finally {
      submitting.current = false
    }
  }

  return (
    <>
      <TargetScope prefix="bot.advanced">
        <SettingsSection
          unframed
          title={m.bots_settings_dangerZone()}
          target="danger"
          copyLinkLabel={m.v15_workspace_copyLink()}
          copiedLabel={m.v15_workspace_copied()}
        >
          <div className="grid gap-2">
            <ConfirmPopover
              destructive
              title={m.bots_schedule_clearAllHistory()}
              description={m.bots_schedule_clearAllHistoryConfirm({ name: botName })}
              confirmLabel={m.common_clear()}
              cancelLabel={m.common_cancel()}
              loading={clearLogs.isPending}
              disabled={!botName || deleteLoading}
              onConfirm={async () => {
                try {
                  await clearLogs.mutateAsync({ botId, teamId })
                  toast.success(m.common_deleteSuccess())
                } catch (error) {
                  toastApiError(error, m.common_deleteFailed())
                }
              }}
            >
              <Button
                variant="ghost"
                size="sm"
                className={actionClass}
                leadingIcon={<Trash2 size={16} strokeWidth={1.7} aria-hidden />}
              >
                {m.bots_schedule_clearAllHistory()}
              </Button>
            </ConfirmPopover>
            <Button
              variant="ghost"
              size="sm"
              loading={deleteLoading}
              leadingIcon={<Trash2 size={16} strokeWidth={1.7} aria-hidden />}
              aria-haspopup="dialog"
              className={actionClass}
              onClick={() => setDialogOpen(true)}
            >
              {m.bots_settings_deleteBot()}
            </Button>
          </div>
        </SettingsSection>
      </TargetScope>

      <Dialog open={dialogOpen} onOpenChange={handleOpenChange}>
        <DialogContent size="lg" showClose>
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void handleSubmit()
            }}
          >
            <DialogHeader>
              <DialogTitle>{m.bots_settings_deleteBot()}</DialogTitle>
              <DialogDescription>{m.bots_settings_deleteBotDescription()}</DialogDescription>
            </DialogHeader>

            <FormStack className="mt-4">
              <FieldStack
                label={m.bots_settings_deleteBotConfirmLabel({ name: botName })}
                htmlFor="delete-bot-confirm-name"
              >
                <Input
                  id="delete-bot-confirm-name"
                  value={confirmText}
                  onValueChange={setConfirmText}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder={botName}
                  disabled={deleteLoading}
                />
              </FieldStack>
            </FormStack>

            <DialogFooter>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={deleteLoading}
                onClick={() => handleOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="danger"
                size="sm"
                disabled={!canDelete}
                loading={deleteLoading}
              >
                {m.common_delete()}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </>
  )
}
