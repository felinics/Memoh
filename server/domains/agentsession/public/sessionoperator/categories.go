package sessionoperator

// HistoryKind values reported by the observer.
const (
	HistoryIndexEventSteer                  HistoryKind = "IndexEvent.Steer"
	HistoryIndexEventSteerUserMessage       HistoryKind = "IndexEvent.Steer.UserMessage"
	HistoryIndexEventSteerAskUserAnswered   HistoryKind = "IndexEvent.Steer.AskUserAnswered"
	HistoryIndexEventSteerSchedule          HistoryKind = "IndexEvent.Steer.Schedule"
	HistoryIndexEventSteerImEvent           HistoryKind = "IndexEvent.Steer.ImEvent"
	HistoryIndexEventSteerSubagentCompleted HistoryKind = "IndexEvent.Steer.SubagentCompleted"
	HistoryIndexEventSteerSubagentAsk       HistoryKind = "IndexEvent.Steer.SubagentAsk"
	HistoryIndexEventSteerTurnAborted       HistoryKind = "IndexEvent.Steer.TurnAborted"
	HistoryIndexEventNoSteer                HistoryKind = "IndexEvent.NoSteer"
	HistoryIndexEventNoSteerProgressNote    HistoryKind = "IndexEvent.NoSteer.ProgressNote"
	HistoryIndexEventNoSteerSubagentCreated HistoryKind = "IndexEvent.NoSteer.SubagentCreated"
	HistoryIndexEventNoSteerCompactionRej   HistoryKind = "IndexEvent.NoSteer.CompactionRejected"
	HistoryIndexEventNoSteerFailureNotice   HistoryKind = "IndexEvent.NoSteer.FailureNotice"
	HistoryAssistantMessageCommentary       HistoryKind = "AssistantMessage.Commentary"
	HistoryAssistantMessageFinal            HistoryKind = "AssistantMessage.Final"
	HistoryCompactionPoint                  HistoryKind = "CompactionPoint"
	HistoryContinuation                     HistoryKind = "Continuation"
	HistoryCompletedSuccess                 HistoryKind = "Completed.Success"
	HistoryCompletedFailure                 HistoryKind = "Completed.Failure"
	HistoryResume                           HistoryKind = "Resume"
	HistoryWorkCompletedTool                HistoryKind = "Work.CompletedTool"
	HistoryWorkEvent                        HistoryKind = "Work.Event"
	HistoryWorkEventExecutionUpdated        HistoryKind = "Work.Event.ExecutionUpdated"
	HistoryWorkEventDynamicEventObserved    HistoryKind = "Work.Event.DynamicEventObserved"
	HistoryWorkEventAwaitTimedOut           HistoryKind = "Work.Event.AwaitTimedOut"
	HistoryWorkReasoning                    HistoryKind = "Work.Reasoning"
	HistoryWorkUnknown                      HistoryKind = "Work.Unknown"
	HistorySnapshotLlmSettings              HistoryKind = "Snapshot.LlmSettings"
	HistorySnapshotPendingTools             HistoryKind = "Snapshot.PendingTools"
	HistorySnapshotAskUser                  HistoryKind = "Snapshot.AskUser"
	HistoryLogProviderRequest               HistoryKind = "Log.ProviderRequest"
	HistoryLogOther                         HistoryKind = "Log.Other"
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
