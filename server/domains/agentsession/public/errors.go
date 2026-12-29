package public

// Stable session and wakeup error codes.
const (
	// CodeInvalidInput indicates validation failure on a session, commit, pagination, or wakeup input.
	CodeInvalidInput = "agentcore.invalid_input"
	// CodeSessionNotFound indicates the target agent session does not exist in the active tenant scope.
	CodeSessionNotFound = "agentcore.session_not_found"
	// CodeSessionAlreadyExists indicates a session with the requested identifier already exists.
	CodeSessionAlreadyExists = "agentcore.session_already_exists"
	// CodeClockConflict indicates a revert_clock, turn_clock, turn_open, main-track head, or pending-tool CAS fencing conflict.
	CodeClockConflict = "agentcore.clock_conflict"
	// CodeScheduleArchiveConflict indicates a mutual-exclusion violation between conversation schedules and archive state.
	CodeScheduleArchiveConflict = "agentcore.schedule_archive_conflict"
	// CodeTurnQueueFull means the turn has no room to admit another command.
	CodeTurnQueueFull = "agentcore.turn_queue_full"
	// CodeRequestLimit and CodeToolLimit distinguish local turn limits from upstream throttling.
	CodeRequestLimit = "agentcore.request_limit"
	CodeToolLimit    = "agentcore.tool_limit"
	// CodeInvalidCommitIndex indicates a commit index is out of range for the target session history.
	CodeInvalidCommitIndex = "agentcore.invalid_commit_index"
	// CodeInvalidPayload indicates a commit payload failed schema validation or JSON decoding.
	CodeInvalidPayload = "agentcore.invalid_payload"
	// CodeWakeupEnqueueFailed indicates a session wakeup job could not be enqueued into River.
	CodeWakeupEnqueueFailed = "agentcore.wakeup_enqueue_failed"
	// CodeStoreFailed indicates an unexpected persistence failure in agentcore.
	CodeStoreFailed = "agentcore.store_failed"
)
