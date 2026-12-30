package transport

import (
	"testing"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestToChatItemDistinctEvents(t *testing.T) {
	t.Parallel()
	pos := &public.CommitPos{CommitIndex: 2, PartIndex: 0}
	exitCode := int32(1)

	items, err := toChatItems([]op.Item{
		{Pos: pos, Content: op.ScheduleEvent{ScheduleID: "sched-1", Description: "Daily", Message: "Run report"}},
		{Pos: pos, Content: op.ExternalEvent{
			Source: "slack", EventID: "ev-1", Text: "Build done",
			Attachments: []op.Attachment{{Kind: "file", MIMEType: "application/pdf", Name: "build.pdf", SizeBytes: 12, StorageKey: "chat/file.pdf"}},
		}},
		{Pos: pos, Content: op.SubagentEvent{Kind: op.SubagentEventCreated, SubagentID: "child-1", ChildName: "worker", Role: "review"}},
		{Pos: pos, Content: op.SubagentEvent{Kind: op.SubagentEventCompleted, SubagentID: "child-1", Summary: "ok"}},
		{Pos: pos, Content: op.SubagentEvent{Kind: op.SubagentEventFailed, SubagentID: "child-1", Summary: "boom"}},
		{Pos: pos, Content: op.SubagentEvent{Kind: op.SubagentEventAsk, SubagentID: "child-1", AskID: 4}},
		{Pos: pos, Content: op.CompactionRejected{Reason: "unsupported"}},
		{Pos: pos, Content: op.WorkEvent{Kind: op.WorkEventExecutionUpdated, ExecutionID: "exec_1", Status: "finished", ExitCode: &exitCode}},
		{Pos: pos, Content: op.WorkEvent{Kind: op.WorkEventDynamicEventObserved, EventID: "term:1:exited"}},
		{Pos: pos, Content: op.WorkEvent{Kind: op.WorkEventAwaitTimedOut, EventIDs: []string{"ev_1"}, Message: "timeout"}},
		{Pos: pos, Content: op.WorkGroup{First: pos, Last: pos, ToolCount: 1, ProgressCount: 2, ReasoningCount: 3, EventCount: 4}},
	})
	if err != nil {
		t.Fatalf("toChatItems() error: %v", err)
	}
	for i, item := range items {
		if item.GetUser() != nil {
			t.Fatalf("items[%d] was misprojected as ChatUserMessage: %+v", i, item)
		}
	}
	if s := items[0].GetSchedule(); s == nil || s.GetScheduleId() != "sched-1" || s.GetDescription() != "Daily" || s.GetMessage() != "Run report" {
		t.Fatalf("schedule item = %+v", s)
	}
	if e := items[1].GetExternalEvent(); e == nil || e.GetSource() != "slack" || e.GetEventId() != "ev-1" || e.GetText() != "Build done" ||
		len(e.GetAttachments()) != 1 || e.GetAttachments()[0].GetKind() != "file" || e.GetAttachments()[0].GetName() != "build.pdf" ||
		e.GetAttachments()[0].GetMimeType() != "application/pdf" || e.GetAttachments()[0].GetSizeBytes() != 12 ||
		e.GetAttachments()[0].GetStorageKey() != "chat/file.pdf" {
		t.Fatalf("external event item = %+v", e)
	}
	if sa := items[2].GetSubagentEvent(); sa == nil || sa.GetKind() != agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_CREATED || sa.GetChildName() != "worker" || sa.GetRole() != "review" {
		t.Fatalf("subagent created = %+v", sa)
	}
	if sa := items[3].GetSubagentEvent(); sa == nil || sa.GetKind() != agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_COMPLETED || sa.GetSummary() != "ok" {
		t.Fatalf("subagent completed = %+v", sa)
	}
	if sa := items[4].GetSubagentEvent(); sa == nil || sa.GetKind() != agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_FAILED || sa.GetSummary() != "boom" {
		t.Fatalf("subagent failed = %+v", sa)
	}
	if sa := items[5].GetSubagentEvent(); sa == nil || sa.GetKind() != agentsessionv1.ChatSubagentEventKind_CHAT_SUBAGENT_EVENT_KIND_ASK || sa.GetAskId() != 4 {
		t.Fatalf("subagent ask = %+v", sa)
	}
	if cr := items[6].GetCompactionRejected(); cr == nil || cr.GetReason() != "unsupported" {
		t.Fatalf("compaction rejected = %+v", cr)
	}
	if we := items[7].GetWorkEvent(); we == nil || we.GetKind() != agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_EXECUTION_UPDATED || we.GetExecutionId() != "exec_1" || we.ExitCode == nil || we.GetExitCode() != 1 {
		t.Fatalf("work execution updated = %+v", we)
	}
	if we := items[8].GetWorkEvent(); we == nil || we.GetKind() != agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_DYNAMIC_EVENT_OBSERVED || we.GetEventId() != "term:1:exited" {
		t.Fatalf("work dynamic observed = %+v", we)
	}
	if we := items[9].GetWorkEvent(); we == nil || we.GetKind() != agentsessionv1.ChatWorkEventKind_CHAT_WORK_EVENT_KIND_AWAIT_TIMED_OUT || len(we.GetEventIds()) != 1 || we.GetMessage() != "timeout" {
		t.Fatalf("work await timed out = %+v", we)
	}
	if wg := items[10].GetWork(); wg == nil || wg.GetToolCount() != 1 || wg.GetProgressCount() != 2 || wg.GetReasoningCount() != 3 || wg.GetEventCount() != 4 {
		t.Fatalf("work group = %+v", wg)
	}
}
