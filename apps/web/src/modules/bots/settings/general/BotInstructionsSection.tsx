import { useLayoutEffect, useRef, useState } from 'react'
import { ChevronRight, FileText } from 'lucide-react'
import { toast } from 'sonner'
import { Button, CalloutBanner, SettingsRow, SettingsSection, Skeleton, Textarea } from '@memohai/ui'
import { useContainerQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useTargetOrchestrator } from '@/shared/targets'
import { resolveBotWorkspaceBackend, resolveContainerLiveState } from '../../overview/overview-helpers'
import { useSettingsFile } from '../use-settings-file'

const AGENTS_MD_PATH = '/data/AGENTS.md'

interface BotInstructionsSectionProps {
  readonly target: string
  readonly botId: string
  readonly teamId?: string
}

export function BotInstructionsSection({ target, botId, teamId }: BotInstructionsSectionProps) {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const containerQuery = useContainerQuery(botId, { teamId })
  const isContainerBot =
    resolveBotWorkspaceBackend(containerQuery.data?.workspace_backend) === 'container'
  const containerLive = resolveContainerLiveState(containerQuery.data)
  const canAccessAgentsMd = isContainerBot && containerLive.isRunning

  const [editingInstructions, setEditingInstructions] = useState(false)
  const editorRef = useRef<HTMLDivElement>(null)
  const instructions = useSettingsFile(
    botId,
    teamId,
    AGENTS_MD_PATH,
    canAccessAgentsMd && editingInstructions,
  )
  useLayoutEffect(() => {
    if (editingInstructions) editorRef.current?.scrollIntoView({ block: 'nearest' })
  }, [editingInstructions])

  const agentsMdReadFailed = Boolean(instructions.error) && !instructions.dirty
  async function handleSaveAgentsMd() {
    if (!canAccessAgentsMd) return
    try {
      if (await instructions.save(instructions.value)) {
        setEditingInstructions(false)
        toast.success(m.bots_settings_saveSuccess())
      }
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  const showEditor = canAccessAgentsMd && editingInstructions

  return (
    <SettingsSection
      title={m.bots_settings_instructions()}
      target={target}
      unframed={showEditor && agentsMdReadFailed}
      copyLinkLabel={m.v15_workspace_copyLink()}
      copiedLabel={m.v15_workspace_copied()}
    >
      {containerQuery.isPending || (containerLive.isBusy && !containerQuery.isError) ? (
        <Skeleton className="h-11 w-full md:h-14" />
      ) : containerQuery.isError ? (
        <SettingsRow first>
          <span className="flex-1">{m.common_loadFailed()}</span>
          <Button size="xs" variant="secondary" onClick={() => void containerQuery.refetch()}>
            {m.common_retry()}
          </Button>
        </SettingsRow>
      ) : !isContainerBot ? (
        <SettingsRow first>
          <span>AGENTS.md</span>
          <span className="ml-auto text-ink-2">{m.common_unavailableOption()}</span>
        </SettingsRow>
      ) : !canAccessAgentsMd ? (
        <SettingsRow
          first
          className="gap-2"
          onClick={targetOrchestrator
            ? () => targetOrchestrator.invokeTarget({ target: 'bot.container.runtime' })
            : undefined}
        >
          <span className="flex-1 text-[13px] text-ink-2 md:text-[14px]">{m.bots_settings_instructionsStopped()}</span>
          {targetOrchestrator && <ChevronRight size={14} className="text-ink-3" aria-hidden />}
        </SettingsRow>
      ) : !editingInstructions ? (
        <SettingsRow
          first
          className="gap-2 md:gap-3"
          onClick={() => setEditingInstructions(true)}
        >
          <FileText size={16} strokeWidth={1.7} className="text-ink-3" aria-hidden />
          <span className="min-w-0 flex-1 truncate" title={AGENTS_MD_PATH}>AGENTS.md</span>
          <span className="text-[13.5px] text-ink-2">{m.common_edit()}</span>
          <ChevronRight size={14} className="text-ink-3" aria-hidden />
        </SettingsRow>
      ) : agentsMdReadFailed ? (
        <CalloutBanner
          tone="danger"
          title={m.common_loadFailed()}
          description={AGENTS_MD_PATH}
          action={
            <Button
              type="button"
              variant="secondary"
              size="xs"
              onClick={() => {
                void instructions.reload().catch(error => toastApiError(error, m.bots_files_loadFailed()))
              }}
            >
              {m.common_retry()}
            </Button>
          }
        />
      ) : (
        <SettingsRow first stack="always">
          <div ref={editorRef} className="flex w-full scroll-mb-4 flex-col gap-2">
            <span className="font-mono text-[11.5px] text-ink-3">{AGENTS_MD_PATH}</span>
            <Textarea
              value={instructions.value}
              onChange={(event) => instructions.change(event.target.value)}
              placeholder={m.common_enterContent()}
              aria-label={AGENTS_MD_PATH}
              rows={10}
              className="max-h-[42dvh] resize-y overflow-y-auto font-mono"
              disabled={instructions.loading || instructions.saving}
            />
            <div className="flex items-center justify-end gap-2">
              <Button
                type="button"
                variant="ghost"
                size="xs"
                className="max-md:h-10 max-md:px-4"
                disabled={instructions.saving}
                onClick={() => {
                  instructions.discard()
                  setEditingInstructions(false)
                }}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="button"
                variant="primary"
                size="xs"
                className="max-md:h-10 max-md:px-4"
                disabled={!instructions.dirty}
                loading={instructions.saving}
                onClick={() => {
                  void handleSaveAgentsMd()
                }}
              >
                {m.common_save()}
              </Button>
            </div>
          </div>
        </SettingsRow>
      )}
    </SettingsSection>
  )
}
