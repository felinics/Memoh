import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  Input,
  SearchableSelect,
  type SearchableSelectOption,
} from '@memohai/ui'
import { UserFacingError, useCreateBotAgentMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { AgentBrandIcon } from './AgentBrandIcon'
import {
  BOT_AGENT_RUNTIME_ACP,
  asBotAgentItem,
  botAgentRuntimeOptions,
  directBotAgentMetadata,
  normalizeAgentID,
  suggestBotAgentName,
  type AcpProfile,
  type BotAgentItem,
} from './agent-helpers'

export interface AddBotAgentDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
  readonly profiles: readonly AcpProfile[]
  readonly agents: readonly BotAgentItem[]
  readonly onCreated: (agent: BotAgentItem) => void
}

export function AddBotAgentDialog({
  open,
  onOpenChange,
  botId,
  teamId,
  profiles,
  agents,
  onCreated,
}: AddBotAgentDialogProps) {
  const m = useMessages()
  const createAgent = useCreateBotAgentMutation()
  const providerOptions = botAgentRuntimeOptions(profiles)

  const [prevOpen, setPrevOpen] = useState(false)
  const [provider, setProvider] = useState('')
  const [name, setName] = useState('')
  const [providerError, setProviderError] = useState('')
  const [nameError, setNameError] = useState('')

  function defaultNameForProvider(targetProvider: string): string {
    const option = providerOptions.find((item) => item.value === targetProvider)
    return suggestBotAgentName(targetProvider, agents, option?.label ?? '')
  }

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      const initialProvider = providerOptions[0]?.value ?? ''
      setProvider(initialProvider)
      setName(initialProvider ? defaultNameForProvider(initialProvider) : '')
      setProviderError('')
      setNameError('')
    }
  }

  function handleSelectProvider(nextProvider: string) {
    const normalized = normalizeAgentID(nextProvider)
    setProvider(normalized)
    setName(normalized ? defaultNameForProvider(normalized) : '')
    if (providerError) setProviderError('')
    if (nameError) setNameError('')
  }

  function handleNameChange(nextName: string) {
    setName(nextName)
    if (nameError) setNameError('')
  }

  function handleDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && createAgent.isPending) return
    onOpenChange(nextOpen)
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (createAgent.isPending) return

    const normalizedProvider = normalizeAgentID(provider)
    const trimmedName = name.trim()

    if (!normalizedProvider) {
      setProviderError(m.bots_agent_providerRequired())
      return
    }
    if (!trimmedName) {
      setNameError(m.bots_agent_nameRequired())
      return
    }

    const option = providerOptions.find((item) => item.value === normalizedProvider)
    if (!option) {
      setProviderError(m.bots_agent_providerRequired())
      return
    }

    let agentMetadata: Record<string, unknown> = { provider: normalizedProvider }
    try {
      if (option.runtime === BOT_AGENT_RUNTIME_ACP) {
        if (!profiles.some((item) => normalizeAgentID(item.id) === normalizedProvider)) {
          throw new UserFacingError(m.bots_agent_providerRequired())
        }
      } else {
        agentMetadata = directBotAgentMetadata(option.runtime) ?? agentMetadata
      }

      const isDirect = option.runtime !== BOT_AGENT_RUNTIME_ACP
      const rawCreated = await createAgent.mutateAsync({
        botId,
        teamId,
        body: {
          name: trimmedName,
          runtime: option.runtime,
          metadata: agentMetadata,
          ...(isDirect ? { enabled: false } : {}),
        },
      })

      onOpenChange(false)
      toast.success(m.bots_agent_added())
      const created = asBotAgentItem(rawCreated)
      if (created) {
        onCreated(created)
      }
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  const selectOptions: SearchableSelectOption[] = providerOptions.map((option) => ({
    value: option.value,
    label: option.label,
    description: option.description,
    keywords: option.keywords,
    icon: <AgentBrandIcon provider={option.value} size={16} />,
  }))

  const submitDisabled =
    !provider.trim() || !name.trim() || createAgent.isPending || providerOptions.length === 0

  return (
    <Dialog open={open} onOpenChange={handleDialogOpenChange}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{m.bots_agent_add()}</DialogTitle>
        </DialogHeader>

        <form
          onSubmit={(event) => {
            void handleSubmit(event)
          }}
          noValidate
        >
          <DialogBody>
            <FormStack>
              <FieldStack label={m.bots_agent_provider()} error={providerError || undefined}>
                <SearchableSelect
                  value={provider}
                  options={selectOptions}
                  onValueChange={handleSelectProvider}
                  placeholder={m.bots_agent_providerPlaceholder()}
                  searchPlaceholder={m.bots_agent_providerSearchPlaceholder()}
                  emptyText={m.bots_agent_providerEmpty()}
                  aria-label={m.bots_agent_provider()}
                  invalid={Boolean(providerError)}
                  disabled={createAgent.isPending}
                />
              </FieldStack>

              <FieldStack
                label={m.common_name()}
                htmlFor="bot-agent-create-name"
                error={nameError || undefined}
              >
                <Input
                  id="bot-agent-create-name"
                  type="text"
                  value={name}
                  onValueChange={handleNameChange}
                  placeholder={m.bots_agent_namePlaceholder()}
                  aria-label={m.common_name()}
                  invalid={Boolean(nameError)}
                  disabled={createAgent.isPending}
                />
              </FieldStack>
            </FormStack>
          </DialogBody>

          <DialogFooter>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={createAgent.isPending}
              onClick={() => handleDialogOpenChange(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              loading={createAgent.isPending}
              disabled={submitDisabled}
            >
              {m.bots_agent_add()}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
