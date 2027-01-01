export interface UIAttachment {
  id?: string
  type: string
  path?: string
  url?: string
  base64?: string
  name?: string
  content_hash?: string
  bot_id?: string
  mime?: string
  size?: number
  storage_key?: string
  metadata?: Record<string, unknown>
}

export interface UIReplyRef {
  message_id?: string
  sender?: string
  preview?: string
  attachments?: UIAttachment[]
}

export interface UIForwardRef {
  message_id?: string
  from_user_id?: string
  from_conversation_id?: string
  sender?: string
  date?: number
}

export interface UITextMessage {
  id: number
  type: 'text'
  content: string
}

export interface UIReasoningTiming {
  duration_ms: number
}

export interface UIReasoningMessage {
  id: number
  type: 'reasoning'
  content: string
  reasoning_timing?: UIReasoningTiming
}

export interface UIExecutionLocation {
  kind: string
  name: string
}

export interface UIBackgroundTask {
  event?: string
  task_id?: string
  bot_id?: string
  session_id?: string
  command?: string
  agent_id?: string
  agent_session_id?: string
  status?: string
  stream?: string
  chunk?: string
  tail?: string
  output_file?: string
  output_tail?: string
  exit_code?: number
  duration?: string
  stalled?: boolean
}

export interface UIToolApprovalOption {
  id: string
  name?: string
  kind?: 'allow_once' | 'allow_always' | 'reject_once' | 'reject_always' | (string & {})
}

export interface UIToolApproval {
  approval_id: string
  short_id?: number
  status: string
  decision_reason?: string
  can_approve?: boolean
  options?: UIToolApprovalOption[]
  selected_option_id?: string
}

export interface UIUserInputOption {
  label_key?: string
  id: string
  label: string
  description?: string
}

export interface UIUserInputQuestion {
  id: string
  text: string
  kind: 'single_select' | 'multi_select' | 'text'
  options?: UIUserInputOption[]
  allow_custom?: boolean
  custom_exclusive?: boolean
  required?: boolean
  placeholder?: string
}

export interface UIUserInputAnswer {
  question_id: string
  question: string
  selected?: UIUserInputOption[]
  custom_text?: string
  text?: string
  skipped?: boolean
}

export interface UIUserInput {
  user_input_id: string
  short_id?: number
  status: string
  questions?: UIUserInputQuestion[]
  answers?: UIUserInputAnswer[]
  can_respond?: boolean
}

export interface UIToolMessage {
  request_id?: string
  trace_id?: string
  id: number
  type: 'tool'
  name: string
  input: unknown
  output?: unknown
  tool_call_id: string
  running: boolean
  progress?: unknown[]
  elapsed_time_seconds?: number
  approval?: UIToolApproval
  execution_location?: UIExecutionLocation
  user_input?: UIUserInput
  background_task?: UIBackgroundTask
  diff?: string
}

export interface UIErrorMessage {
  request_id?: string
  trace_id?: string
  id: number
  type: 'error'
  code?: string
  content: string
  args?: Record<string, string>
}

export interface UINoticeMessage {
  id: number
  type: 'notice'
  name?: string
  content: string
  args?: Record<string, string>
}

export type UIMessage =
  | UITextMessage
  | UIReasoningMessage
  | UIToolMessage
  | UIErrorMessage
  | UINoticeMessage

export type RuntimeRunStatus =
  | 'admitting'
  | 'running'
  | 'waiting_decision'
  | 'aborting'
  | 'finishing'
  | 'completed'
  | 'aborted'
  | 'errored'
  | 'lost'

export interface RuntimeCurrentRunView {
  run_id: string
  status: RuntimeRunStatus
  messages: UIMessage[]
}

export interface WSUserInputAnswer {
  question_id: string
  option_ids?: string[]
  custom_text?: string
  text?: string
  skipped?: boolean
}
