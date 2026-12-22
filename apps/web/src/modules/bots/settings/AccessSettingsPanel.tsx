import { Tabs, TabsContent, TabsList, TabsTrigger } from '@memohai/ui'
import { useState } from 'react'
import { useMessages } from '@/infra/i18n'
import { useTargetOrchestrator } from '@/shared/targets'
import { ChannelMembersTab } from './access/ChannelMembersTab'
import { workspaceExtensions } from '@/data/edition-extensions'

export interface AccessSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
}

export function AccessSettingsPanel({ botId, teamId }: AccessSettingsPanelProps) {
  const m = useMessages()
  const [tab, setTab] = useState<'channel' | 'workspace'>('channel')
  const targetOrchestrator = useTargetOrchestrator()
  const activeTarget = targetOrchestrator?.activeTarget ?? null
  const [prevActiveTarget, setPrevActiveTarget] = useState<string | null>(null)

  if (activeTarget !== prevActiveTarget) {
    setPrevActiveTarget(activeTarget)
    if (activeTarget === 'bot.access.workspace-members') {
      setTab('workspace')
    } else if (activeTarget === 'bot.access.mode' || activeTarget === 'bot.access.members') {
      setTab('channel')
    }
  }

  const WorkspaceMembersTab = workspaceExtensions().members
  if (!WorkspaceMembersTab) return <ChannelMembersTab key={botId} botId={botId} teamId={teamId} />

  return (
    <Tabs
      value={tab}
      onValueChange={(nextValue) => {
        if (nextValue === 'channel' || nextValue === 'workspace') {
          setTab(nextValue)
        }
      }}
      className="w-full"
    >
      <TabsList variant="underline" className="mx-3.5 mb-3.5 w-auto border-0 [&_[data-slot=tabs-trigger]]:px-0">
        <TabsTrigger value="channel">{m.bots_access_channelTab()}</TabsTrigger>
        <TabsTrigger value="workspace">{m.bots_access_workspaceTab()}</TabsTrigger>
      </TabsList>

      <TabsContent value="channel">
        <ChannelMembersTab key={botId} botId={botId} teamId={teamId} />
      </TabsContent>

      <TabsContent value="workspace">
        <WorkspaceMembersTab key={botId} botId={botId} teamId={teamId} />
      </TabsContent>
    </Tabs>
  )
}
