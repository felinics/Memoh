import type { UIToolApproval } from '@memohai/core/chat-engine'
import { Button } from '@memohai/ui'
import { type Messages, useMessages } from '@/infra/i18n'

interface ApprovalActionsProps {
  readonly approval: UIToolApproval
  readonly onRespondApproval: (
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) => void
}

// The agent supplies the display name, but only the kind determines what
// choosing the option authorizes. Always show our scope before its label.
function optionKindLabel(kind: string | undefined, m: Messages) {
  switch (kind) {
    case 'allow_once': return m.chat_approval_option_allowOnce()
    case 'allow_always': return m.chat_approval_option_allowAlways()
    case 'reject_once': return m.chat_approval_option_rejectOnce()
    case 'reject_always': return m.chat_approval_option_rejectAlways()
    default: return null
  }
}

export function ApprovalActions({ approval, onRespondApproval }: ApprovalActionsProps) {
  const m = useMessages()
  const options = approval.options ?? []
  const reject = (
    <Button size="xs" variant="ghost" onClick={() => onRespondApproval(approval, 'reject')}>
      {m.chat_approval_confirmReject()}
    </Button>
  )
  if (Array.isArray(options) && options.length === 0) {
    return (
      <>
        {reject}
        <Button size="xs" variant="bot-accent" onClick={() => onRespondApproval(approval, 'approve')}>
          {m.chat_approval_option_allowOnce()}
        </Button>
      </>
    )
  }

  // A malformed option set cannot be treated as a native binary approval.
  const seen = new Set<string>()
  if (!Array.isArray(options)) return reject
  const actions = []
  for (const option of options) {
    const id = option?.id
    const kind = typeof option?.kind === 'string' ? option.kind.trim().toLowerCase() : ''
    const label = optionKindLabel(kind, m)
    if (!label || typeof id !== 'string' || !id.trim() || seen.has(id)) return reject
    seen.add(id)
    actions.push({
      id, kind, label,
      name: typeof option.name === 'string' && option.name.trim() ? option.name.trim() : id,
      approves: kind === 'allow_once' || kind === 'allow_always',
    })
  }
  return (
    <>
      {actions.map(({ id, label, name, approves }) => (
        <Button
          key={id}
          size="xs"
          variant={approves ? 'bot-accent' : 'ghost'}
          className="max-w-full"
          onClick={() => onRespondApproval(approval, approves ? 'approve' : 'reject', id)}
        >
          <span className="shrink-0">{label}</span>
          <span className="truncate" title={name}>
            <span aria-hidden="true"> — </span>
            {m.chat_approval_agentOption()}: <bdi>{name}</bdi>
          </span>
        </Button>
      ))}
      {!actions.some(({ kind }) => kind === 'reject_once') && reject}
    </>
  )
}
