package domain

// ProgressSourceID identifies a recorded progress note.
func ProgressSourceID(id string) string { return "progress:" + id }

// ControlSourceID identifies a command decision or rejection.
func ControlSourceID(id string) string { return "control:" + id }

// StopSourceID identifies one stop payload independently of its group position.
func StopSourceID(kind CommitType, source string) string {
	return "stop:" + string(kind) + ":" + source
}

// ControlFailureSourceID identifies the terminal failure of a control command.
func ControlFailureSourceID(id string) string {
	return StopSourceID(CommitTypeCompletedFailure, ControlSourceID(id))
}

// ExecutionExitSourceID identifies the durable background execution completion notice.
func ExecutionExitSourceID(executionID string) string {
	return "execution_exit:" + executionID
}

// AdmissionSourceIDs lists the persisted sources that prevent reuse of a message ID.
func AdmissionSourceIDs(id string) []string {
	return []string{id, ControlSourceID(id), ProgressSourceID(id), ControlFailureSourceID(id)}
}
