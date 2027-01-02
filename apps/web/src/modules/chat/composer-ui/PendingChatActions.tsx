import { Button, IconButton, Input, Spinner } from '@memohai/ui'
import { X } from 'lucide-react'
import { useState } from 'react'
import type { ConversationView } from '@/data/chat/chatHistory'
import type { AskAnswers, useChatTurn } from '@/data/chat/chatTurn'
import { useMessages } from '@/infra/i18n'

type Turn = ReturnType<typeof useChatTurn>
type Ask = ConversationView['pendingAsks'][number]
type Choice = { selected: string[]; note: string; skipped: boolean }
const empty: Choice = { selected: [], note: '', skipped: false }

export function buildAnswers(form: Ask, choices: ReadonlyMap<string, Choice>): AskAnswers | undefined {
  const answers: AskAnswers = Object.create(null)
  for (const question of form.questions) {
    const choice = choices.get(question.id) ?? empty
    const selected = question.options.map(option => option.label).filter(label => choice.selected.includes(label))
    const note = choice.note.trim() || undefined
    if (!choice.skipped && ((!selected.length && !note) || note?.includes('\0') ||
      (!question.isMultiSelect && selected.length + Number(!!note) > 1))) return
    answers[question.id] = choice.skipped ? { skipped: true, answers: [] }
      : { skipped: false, answers: selected, userNote: note }
  }
  return form.questions.length ? answers : undefined
}

function AskForm({ form, turn, revision }: { form: Ask; turn: Turn; revision: bigint }) {
  const m = useMessages()
  const [choices, setChoices] = useState(new Map<string, Choice>())
  const [status, setStatus] = useState<'editing' | 'sending' | 'accepted' | 'error' | 'unknown'>('editing')
  const answers = buildAnswers(form, choices)
  const waiting = status === 'accepted' && (turn.busy || !!turn.live || turn.history.data?.turnOpen)
  const locked = status === 'sending' || waiting
  async function submit() {
    if (!answers || locked || turn.busy) return
    setStatus('sending')
    const admitted = await turn.answer(form.askId, revision, answers)
    if (admitted) setChoices(new Map())
    setStatus(admitted ? 'accepted' : admitted === false ? 'unknown' : 'error')
  }
  return (
    <form className="space-y-3 rounded-2xl border border-card-border bg-raised p-3 text-sm" onSubmit={event => {
      event.preventDefault()
      void submit()
    }}>
      <div className="font-medium">{m.chat_ask_title()}</div>
      {form.questions.map(question => {
        const choice = choices.get(question.id) ?? empty
        function update(next: Choice) {
          setChoices(previous => new Map(previous).set(question.id, next))
          setStatus('editing')
        }
        return (
          <fieldset key={question.id} disabled={locked} className="min-w-0 space-y-1.5">
            <legend className="mb-1 break-words">{question.header && `${question.header}: `}{question.question}</legend>
            {question.options.map(option => (
              <label key={option.label} className="flex cursor-pointer items-start gap-2 rounded-lg p-1 hover:bg-hover">
                <input type={question.isMultiSelect ? 'checkbox' : 'radio'} name={question.id}
                  className="mt-1 shrink-0" checked={choice.selected.includes(option.label)}
                  onChange={event => update(question.isMultiSelect ? {
                    ...choice, skipped: false, selected: event.target.checked
                      ? [...choice.selected, option.label] : choice.selected.filter(label => label !== option.label),
                  } : { ...empty, selected: [option.label] })} />
                <span className="min-w-0 break-words">{option.label}
                  {option.description && <span className="block text-xs text-ink-3">{option.description}</span>}
                </span>
              </label>
            ))}
            <Input type={question.isSecret ? 'password' : 'text'} aria-label={question.question}
              placeholder={question.options.length ? m.chat_tools_userInputCustomOption() : m.chat_tools_userInputPlaceholder()}
              autoComplete={question.isSecret ? 'new-password' : 'off'} value={choice.note}
              onChange={event => update({ selected: question.isMultiSelect ? choice.selected : [], note: event.target.value, skipped: false })} />
            <label className="flex items-center gap-2 p-1 text-ink-2">
              <input type="checkbox" checked={choice.skipped} onChange={event => update({ ...empty, skipped: event.target.checked })} />
              {m.chat_ask_skip()}
            </label>
          </fieldset>
        )
      })}
      {(status === 'error' || (status === 'accepted' && !waiting)) && <p role="alert">{m.chat_sendFailed()}</p>}
      {status === 'unknown' && <p role="alert">{m.chat_sendOutcomeUnknown()}</p>}
      <Button type="submit" variant="primary" size="sm" disabled={!answers || turn.busy || locked} loading={status === 'sending'}>
        {waiting ? m.chat_ask_submitted() : m.chat_tools_submitUserInput()}
      </Button>
    </form>
  )
}

export function PendingChatActions({ turn }: { turn: Turn }) {
  const m = useMessages()
  const saved = turn.history.data
  if (!saved) return null
  const forms = saved.sessionType === 'subagent' || saved.parentConversationId ? [] : saved.pendingAsks
  const pending = saved.pending.filter(item => item.messageId && item.messageId !== saved.activeMessageId)
  // A resumed watch has only a message ID, not the original action or callback.
  const failed = turn.receipts.filter(receipt => receipt.result?.status === 'failed')
  if (!forms.length && !pending.length && !failed.length && !turn.cancelling.isError) return null
  return (
    <div className="mb-2 max-h-[35dvh] space-y-2 overflow-y-auto text-sm">
      {failed.map(({ messageId }) => (
        <div key={messageId} role="alert" className="flex items-center gap-2 text-danger">
          {m.chat_control_configFailed()}
          <Button variant="ghost" size="xs" onClick={() => turn.dismissReceipt(messageId)}>{m.common_close()}</Button>
        </div>
      ))}
      {pending.length > 0 && (
        <div className="rounded-2xl border border-card-border bg-raised px-3 py-2">
          <div className="text-xs text-ink-2">{m.chat_queue_count({ count: pending.length })}</div>
          {pending.map(item => (
            <div className="flex items-center justify-between gap-2" key={item.messageId}>
              <span className="truncate">{item.text || item.attachments.map(file => file.name).join(', ')}</span>
              <IconButton size="sm" label={m.chat_control_cancelPending()} disabled={turn.cancelling.isPending}
                onClick={() => turn.cancelling.mutate(item.messageId)}>
                {turn.cancelling.isPending && turn.cancelling.variables === item.messageId ? <Spinner size="xs" /> : <X size={15} />}
              </IconButton>
            </div>
          ))}
        </div>
      )}
      {turn.cancelling.isError && <div role="alert">{m.chat_control_cancelFailed()}
        <Button variant="ghost" size="xs" onClick={turn.cancelling.reset}>{m.common_close()}</Button></div>}
      {forms.map(form => <AskForm key={`${saved.revertClock}:${form.askId}`} form={form} revision={saved.revertClock} turn={turn} />)}
    </div>
  )
}
