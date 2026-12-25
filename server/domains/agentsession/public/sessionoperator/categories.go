package sessionoperator

// HistoryKind values reported by the observer.
const (
	HistoryIndexEventSteer            HistoryKind = "IndexEvent.Steer"
	HistoryIndexEventNoSteer          HistoryKind = "IndexEvent.NoSteer"
	HistoryAssistantMessageCommentary HistoryKind = "AssistantMessage.Commentary"
	HistoryAssistantMessageFinal      HistoryKind = "AssistantMessage.Final"
	HistoryCompactionPoint            HistoryKind = "CompactionPoint"
	HistoryContinuation               HistoryKind = "Continuation"
	HistoryCompletedSuccess           HistoryKind = "Completed.Success"
	HistoryCompletedFailure           HistoryKind = "Completed.Failure"
	HistoryResume                     HistoryKind = "Resume"
	HistoryWorkCompletedTool          HistoryKind = "Work.CompletedTool"
	HistoryWorkEvent                  HistoryKind = "Work.Event"
	HistoryWorkReasoning              HistoryKind = "Work.Reasoning"
	HistoryWorkUnknown                HistoryKind = "Work.Unknown"
	HistorySnapshotLlmSettings        HistoryKind = "Snapshot.LlmSettings"
	HistorySnapshotPendingTools       HistoryKind = "Snapshot.PendingTools"
	HistorySnapshotAskUser            HistoryKind = "Snapshot.AskUser"
	HistoryLogProviderRequest         HistoryKind = "Log.ProviderRequest"
	HistoryLogOther                   HistoryKind = "Log.Other"
)

// Stage values reported by the observer.
const (
	StageEmpty               Stage = "empty"
	StageUserMessage         Stage = "user_message"
	StageAssistantCommentary Stage = "assistant_commentary"
	StageAssistantFinal      Stage = "assistant_final"
	StageToolPending         Stage = "tool_pending"
	StageAwaitPending        Stage = "await_pending"
	StageToolCompleted       Stage = "tool_completed"
	StageResuming            Stage = "resuming"
	StageCompacted           Stage = "compacted"
	StageCompletedSuccess    Stage = "completed_success"
	StageCompletedFailure    Stage = "completed_failure"
)

// ResumeReason values reported by the observer.
const (
	ResumeUserRequest ResumeReason = "user_request"
	ResumeRecovery    ResumeReason = "recovery"
	ResumeHandoff     ResumeReason = "handoff"
)
