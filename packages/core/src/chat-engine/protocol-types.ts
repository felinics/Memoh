/**
 * Pure TypeScript wire & protocol types for Memoh chat sessions, UI turns,
 * real-time runtime projections, and WebSocket/SSE events.
 * Zero framework or SDK runtime dependencies.
 */

export interface SessionSummary {
  id: string
  bot_id: string
  bot_agent_id?: string
  route_id?: string
  channel_type?: string
  type?: string
  session_mode?: string
  runtime_type?: string
  title: string
  metadata?: Record<string, unknown>
  runtime_metadata?: Record<string, unknown>
  parent_session_id?: string
  /** Immutable bot-workdir binding; empty for unbound sessions. */
  workdir_id?: string
  created_at?: string
  updated_at?: string
  created_by_user_id?: string
  route_metadata?: Record<string, unknown>
  route_conversation_type?: string
  /** Session's persisted (model, effort) pair; empty = no memory. */
  preferred_external_model_id?: string
  model_preference_revision?: string
  preferred_chat_model_id?: string
  preferred_reasoning_effort?: string
}

export interface SessionTouchedEvent {
  type: 'session_touched'
  session_id: string
  updated_at?: string
  /** A persisted background notification may arrive without a live turn. */
  reason?: 'background_task'
}

export interface SessionTitleChangedEvent {
  type: 'session_title_changed'
  session_id: string
  title: string
}

export interface SessionCreatedEvent {
  type: 'session_created'
  session_id: string
  session_type?: string
  title?: string
}

export interface ScheduleChangedEvent {
  type: 'schedule_changed'
  schedule_id: string
  session_id?: string
}

export interface BotSessionActivityDroppedEvent {
  type: 'dropped'
  count?: number
}

export interface BotSessionActivityPingEvent {
  type: 'ping'
}

export interface SessionCompactionEvent {
  type: 'session_compaction'
  session_ids: string[]
}

export type BotSessionActivityEvent =
  | { type: 'activity_ready', cache_invalidation: boolean }
  | { type: 'session_invalidated', session_id: string }
  | SessionTouchedEvent
  | SessionTitleChangedEvent
  | SessionCreatedEvent
  | ScheduleChangedEvent
  | BotSessionActivityDroppedEvent
  | BotSessionActivityPingEvent
  | SessionCompactionEvent

export interface FetchMessagesOptions {
  limit?: number
  before?: string
  beforeMessageId?: string
  session_id?: string
}

export interface ChatAttachment {
  type: string
  base64: string
  mime?: string
  name?: string
}

export interface RequestedSkillSelection {
  name: string
  display_name?: string
  description?: string
  source_kind?: string
  state?: string
}

export interface RequestedSkillRequest {
  name: string
}

export interface CommandActionListItem {
  i18n_key?: string
  id?: string
  title: string
  description?: string
  kind?: string
}

export interface CommandActionResult {
  data?: unknown
  notice?: string
  text_key?: string
  kind: string
  title?: string
  text?: string
  items?: CommandActionListItem[]
}

export interface CommandEventResponse {
  request_id?: string
  trace_id?: string
  type: 'command_result' | 'command_error'
  invocation_id?: string
  composer_scope?: string
  session_id?: string
  action_id?: string
  terminal: boolean
  result?: CommandActionResult
  code?: string
  message?: string
}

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

export interface UIAttachmentsMessage {
  id: number
  type: 'attachments'
  attachments: UIAttachment[]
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

export interface UICommandMessage {
  id: number
  type: 'command'
  name?: string
  content: string
}

export interface UIStatusMessage {
  id: number
  type: 'status'
  name?: string
  args?: Record<string, string>
}

export type UIMessage =
  | UITextMessage
  | UIReasoningMessage
  | UIToolMessage
  | UIAttachmentsMessage
  | UIErrorMessage
  | UINoticeMessage
  | UICommandMessage
  | UIStatusMessage

export interface UISkillActivationSkill {
  name: string
  display_name?: string
  description?: string
  source_kind?: string
  state?: string
}

export interface UISkillActivation {
  skills?: UISkillActivationSkill[]
  prompt?: string
}

export interface UIUserTurn {
  turn_id: string
  turn_position?: number
  role: 'user'
  text: string
  user_message_kind?: string
  skill_activation?: UISkillActivation
  attachments?: UIAttachment[]
  reply?: UIReplyRef
  forward?: UIForwardRef
  timestamp: string
  platform?: string
  sender_display_name?: string
  sender_avatar_url?: string
  sender_user_id?: string
  external_message_id?: string
  id?: string
}

export interface UIAssistantTurn {
  runtime_forkable?: boolean
  turn_id: string
  turn_position?: number
  role: 'assistant'
  messages: UIMessage[]
  timestamp: string
  platform?: string
  external_message_id?: string
  id?: string
}

export interface UISystemTurn {
  turn_id: string
  turn_position?: number
  role: 'system'
  kind?: 'background_task' | string
  background_task?: UIBackgroundTask
  timestamp: string
  platform?: string
  id?: string
}

export type UITurn = UIUserTurn | UIAssistantTurn | UISystemTurn

export interface UIStreamRunAcceptedEvent {
  request_id?: string
  trace_id?: string
  type: 'run_accepted'
  run_id: string
  invocation_id: string
  session_id: string
  turn_id: string
  turn_position?: number
  epoch?: string
  seq?: number
  duplicate?: boolean
}

export interface UIStreamRunRejectedEvent {
  request_id?: string
  trace_id?: string
  type: 'run_rejected'
  invocation_id: string
  session_id: string
  code: string
  message: string
}

export interface UIStreamErrorEvent {
  request_id?: string
  trace_id?: string
  type: 'error'
  run_id?: string
  invocation_id?: string
  session_id?: string
  code?: string
  message: string
  args?: Record<string, string>
}

export interface UIStreamSessionCreatedEvent {
  type: 'session_created'
  invocation_id: string
  session_id: string
  workdir_id?: string
}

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

export interface RuntimeCursor {
  epoch: string
  seq: number
}

export interface RuntimeRunOperation {
  kind: 'retry' | 'edit'
  replace_from_message_id: string
  replacement_user_turn?: UIUserTurn
}

export type RuntimeRetryReason = 'rate_limited' | 'server_error' | 'stream_incomplete' | 'network'

export interface RuntimeRunRetry {
  attempt: number
  max_attempt: number
  delay_ms: number
  reason?: RuntimeRetryReason
  retry_at: string
}

export interface RuntimeSteerTurnView {
  item_id: string
  status: 'claimed' | 'applied'
  text: string
  turn_id?: string
  turn_position?: number
  after_message_id: number
  timestamp: string
}

export interface RuntimeCurrentRunView {
  request_id?: string
  trace_id?: string
  resume_turn?: UIAssistantTurn
  configuration_only?: boolean
  run_id: string
  turn_id: string
  turn_position?: number
  invocation_id?: string
  generation: string
  status: RuntimeRunStatus
  owner_id?: string
  owner_lease_expires_at?: string
  started_at: string
  updated_at: string
  messages: UIMessage[]
  request_user_turn?: UIUserTurn
  user_turns?: UIUserTurn[]
  steer_turns?: RuntimeSteerTurnView[]
  error_code?: string
  proposed_terminal_status?: RuntimeRunStatus
  finish_proposed_at?: string
  operation?: RuntimeRunOperation
  retry?: RuntimeRunRetry
}

export interface RuntimeSnapshot {
  bot_id: string
  session_id: string
  epoch: string
  seq: number
  current_run_view?: RuntimeCurrentRunView
  updated_at: string
}

export interface RuntimeCurrentRunPatch {
  request_id?: string
  trace_id?: string
  run_id: string
  status?: RuntimeRunStatus
  error_code?: string
  updated_at?: string
  owner_lease_expires_at?: string
  retry?: RuntimeRunRetry
  clear_retry?: boolean
}

export interface RuntimeMessageAppend {
  id: number
  type: 'text' | 'reasoning'
  content: string
}

export interface RuntimeProgressAppend {
  id: number
  progress: unknown
  input?: unknown
}

export interface RuntimeDelta {
  current_run_view?: RuntimeCurrentRunView
  run?: RuntimeCurrentRunPatch
  user_turn_upserts?: UIUserTurn[]
  steer_turn_upserts?: RuntimeSteerTurnView[]
  steer_turn_removals?: string[]
  message_appends?: RuntimeMessageAppend[]
  progress_appends?: RuntimeProgressAppend[]
  message_upserts?: UIMessage[]
  reset_messages?: boolean
}

export interface UIRuntimeSnapshotEvent {
  type: 'runtime_snapshot'
  session_id: string
  epoch: string
  seq: number
  snapshot: RuntimeSnapshot
}

export interface UIRuntimeDeltaEvent {
  type: 'runtime_delta'
  session_id: string
  epoch: string
  seq: number
  delta: RuntimeDelta
}

export interface UIRuntimeDroppedEvent {
  type: 'runtime_dropped'
  session_id: string
  epoch: string
  seq: number
  message?: string
}

export interface UIControlAckEvent {
  request_id?: string
  trace_id?: string
  type: 'control_ack'
  session_id: string
  run_id: string
  control: 'abort' | 'tool_approval_response' | 'user_input_response'
  control_id: string
  applied: boolean
  code?: string
}

export type UIRuntimeEvent =
  | UIRuntimeSnapshotEvent
  | UIRuntimeDeltaEvent
  | UIRuntimeDroppedEvent

export interface UIStreamModelPreferenceSettledEvent {
  type: 'model_preference_settled'
  invocation_id: string
  run_id: string
  session_id: string
}

export type UIStreamEvent =
  | UIStreamModelPreferenceSettledEvent
  | UIStreamRunAcceptedEvent
  | UIStreamRunRejectedEvent
  | UIStreamErrorEvent
  | UIStreamSessionCreatedEvent
  | UIRuntimeEvent
  | UIControlAckEvent
  | CommandEventResponse

export type UIStreamEventHandler = (event: UIStreamEvent) => void

export interface WSUserInputAnswer {
  question_id: string
  option_ids?: string[]
  custom_text?: string
  text?: string
  skipped?: boolean
}

export interface WSTurnOptions {
  model_id?: string
  reasoning_effort?: string
  workspace_target_id?: string
}

export type WSClientMessage =
  | ({
      type: 'message'
      invocation_id: string
      session_id?: string
      composer_scope?: string
      workdir_id?: string
      text?: string
      attachments?: ChatAttachment[]
      requested_skills?: RequestedSkillRequest[]
    } & WSTurnOptions)
  | ({
      type: 'retry_message'
      invocation_id: string
      session_id: string
      turn_id: string
    } & WSTurnOptions)
  | ({
      type: 'edit_message'
      invocation_id: string
      session_id: string
      turn_id: string
      text?: string
      attachments?: ChatAttachment[]
    } & WSTurnOptions)
  | {
      type: 'abort'
      run_id: string
      session_id: string
      control_id: string
    }
  | {
      type: 'tool_approval_response'
      run_id: string
      session_id: string
      decision_id: string
      control_id: string
      decision: 'approve' | 'reject'
      option_id?: string
      reason?: string
    }
  | {
      type: 'user_input_response'
      run_id: string
      session_id: string
      decision_id: string
      control_id: string
      answers?: WSUserInputAnswer[]
      canceled?: boolean
      reason?: string
    }
  | {
      type: 'runtime_subscribe'
      session_id: string
      cursor?: RuntimeCursor
    }
  | {
      type: 'runtime_unsubscribe'
      session_id: string
    }
