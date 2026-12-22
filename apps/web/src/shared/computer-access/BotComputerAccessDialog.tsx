import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@memohai/ui'
import { Settings } from 'lucide-react'
import { useMessages } from '@/infra/i18n'
import {
  ComputerAccessList,
  type ComputerAccessSubject,
} from './ComputerAccessList'

export interface BotComputerAccessDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly runtime?: ComputerAccessSubject | null
  readonly bot?: ComputerAccessSubject | null
  /** Re-emitted from zero-state ghost row so the host can open the Connect Computer wizard. */
  readonly onAddComputer?: () => void
  /** Optional exit action shown in bot perspective to navigate to Global Settings → Computers. */
  readonly onManageComputers?: () => void
  readonly teamId?: string
}

export function BotComputerAccessDialog({
  open,
  onOpenChange,
  runtime,
  bot,
  onAddComputer,
  onManageComputers,
  teamId,
}: BotComputerAccessDialogProps) {
  const m = useMessages()
  const subject: 'runtime' | 'bot' = runtime ? 'runtime' : 'bot'
  const subjectName = subject === 'runtime' ? (runtime?.name ?? '') : (bot?.name ?? '')

  function handleAddComputer() {
    onOpenChange(false)
    onAddComputer?.()
  }

  function handleManageComputers() {
    onOpenChange(false)
    onManageComputers?.()
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        <DialogHeader className="pr-8">
          <DialogTitle className="break-words">{subjectName}</DialogTitle>
          <DialogDescription>
            {subject === 'runtime'
              ? m.computerAccess_subtitleRuntime()
              : m.computerAccess_subtitleBot()}
          </DialogDescription>
        </DialogHeader>

        <DialogBody>
          <ComputerAccessList
            runtime={runtime}
            bot={bot}
            onAddComputer={onAddComputer ? handleAddComputer : undefined}
            teamId={teamId}
          />
        </DialogBody>

        <DialogFooter>
          {subject === 'bot' && onManageComputers && (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              leadingIcon={<Settings size={14} strokeWidth={1.65} aria-hidden="true" />}
              onClick={handleManageComputers}
            >
              {m.chat_continueOn_manageComputers()}
            </Button>
          )}
          <Button
            type="button"
            variant="primary"
            size="sm"
            onClick={() => onOpenChange(false)}
          >
            {m.computerAccess_done()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
