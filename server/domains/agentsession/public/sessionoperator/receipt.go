package sessionoperator

// ControlReceipt describes a single command. Revision zero is a real revision.
// The result of requesting continuation is separate from the rewind decision.
type ControlReceipt struct {
	// CommandID identifies the original request across retries.
	CommandID string `json:"command_id"`
	// Kind identifies the configuration, compaction or rewind operation.
	Kind string `json:"kind"`
	// Status reports the command decision, not the outcome of the whole turn.
	Status string `json:"status"`
	// RevertClock is the targeted history revision, if known.
	RevertClock *int64 `json:"revert_clock,omitzero"`
	// CommitIndex identifies the decision group or the last group retained by a rewind.
	CommitIndex *int64 `json:"commit_index,omitzero"`
	// RejectionCode is the public reason for rejecting the command.
	RejectionCode string `json:"rejection_code,omitzero"`
	// Compacted reports whether the decision wrote a compaction checkpoint.
	Compacted bool `json:"compacted"`
	// Blocked reports whether the decision stopped ongoing work.
	Blocked bool `json:"blocked"`
	// ProviderID identifies the provider at the configuration decision.
	ProviderID string `json:"provider_id,omitzero"`
	// Model is the model selected by that decision.
	Model string `json:"model,omitzero"`
	// Protocol is the selected provider's protocol at that revision.
	Protocol string `json:"protocol,omitzero"`
	// ReasoningEffort is the reasoning preference recorded with the decision.
	ReasoningEffort string `json:"reasoning_effort,omitzero"`
	// ServiceTier is the service preference recorded with the decision.
	ServiceTier string `json:"service_tier,omitzero"`
	// ResultingRevertClock is the new revision created by a committed rewind.
	ResultingRevertClock *int64 `json:"resulting_revert_clock,omitzero"`
	// ResumeCommandID identifies the optional continuation of a rewind.
	ResumeCommandID string `json:"resume_command_id,omitzero"`
	// ResumeStatus describes continuation admission independently of rewind success.
	ResumeStatus string `json:"resume_status,omitzero"`
	// ResumeErrorCode reports a public admission or wakeup error.
	ResumeErrorCode string `json:"resume_error_code,omitzero"`
}
