package turncontrol

import (
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestTurnStarterSource(t *testing.T) {
	t.Parallel()
	const revision = int64(3)
	id := uuid.NewV7().String()
	customer := func(in Input) store.TurnControl {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: string(raw)}
	}
	command := func(action op.Command) store.TurnControl {
		t.Helper()
		cmd, err := NewCommand(action)
		if err != nil {
			t.Fatal(err)
		}
		return customer(Input{Command: &cmd})
	}
	system := func(ctrl SystemControl, err error) store.TurnControl {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		control, _, err := EncodeSystemControl(ctrl)
		if err != nil {
			t.Fatal(err)
		}
		return control
	}
	schedule := uuid.NewV7()
	form := op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which?"}}}

	answer := &op.AnswerCommand{AskID: 1, ExpectedTurnClock: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {Skipped: true}}}}

	for _, tc := range []struct {
		name    string
		control store.TurnControl
		want    string // empty for a control that never opens or continues a turn
		invalid bool
	}{
		{name: "message", control: customer(Input{Text: "hi"}), want: id},
		{name: "follow-up", control: customer(Input{Text: "hi", Predecessor: "owner"}), want: id},
		{name: "attachment", control: customer(Input{Attachments: []op.Attachment{{}}}), want: id},
		{name: "answer", control: customer(Input{Answer: answer}), want: id},
		{name: "managed message on this revision", control: customer(Input{Text: "hi", ManagedRevertClock: new(revision)}), want: id},
		{name: "managed message on another revision", control: customer(Input{Text: "hi", ManagedRevertClock: new(revision - 1)})},
		{name: "resume", control: command(&op.ResumeCommand{}), want: domain.ControlSourceID(id)},
		{name: "config then resume", control: customer(Input{Command: &Command{Kind: CommandConfig, Model: "m", Resume: new(true)}}), want: domain.ControlSourceID(id)},
		{name: "config only", control: command(&op.ConfigCommand{Model: "m"})},
		{name: "compact then resume", control: customer(Input{Command: &Command{Kind: CommandCompact, Resume: new(true)}}), want: domain.ControlSourceID(id)},
		{name: "compact only", control: command(&op.CompactCommand{})},
		{name: "progress note", control: command(&op.ProgressCommand{Text: "note"})},
		{name: "form creation", control: command(&op.CreateAskCommand{Form: form})},
		{name: "schedule", control: system(NewScheduleDeliveryControl(schedule, 2)), want: store.ScheduleDelivery{ID: schedule, Sequence: 2}.SourceID()},
		{
			name: "script exit",
			control: system(NewExecutionUpdatedControl(ExecutionUpdatedControl{
				InstanceID: "i", DispatchID: "d", WorkspaceID: "w", ExecutionID: "exec", EventID: "e",
			})),
			want: domain.ExecutionExitSourceID("exec"),
		},
		{name: "subagent completed", control: system(NewSubagentNotificationControl("child-done", string(domain.SubagentNotificationKindCompleted))), want: "child-done"},
		{name: "subagent ask", control: system(NewSubagentNotificationControl("child-ask", string(domain.SubagentNotificationKindAsk))), want: "child-ask"},
		{name: "subagent created", control: system(NewSubagentNotificationControl("child-new", string(domain.SubagentNotificationKindCreated)))},
		{name: "event ready", control: system(NewEventReadyControl("i", "terminal:t:exited", ""))},
		{name: "await timeout", control: system(NewAwaitTimeoutControl("i"))},
		{name: "recovery", control: system(SystemControl{Kind: SystemKindRecoveryResume, RecoveryResume: &RecoveryResumeControl{InterruptedTurnClock: 1, MainTrackCommitIndex: 1}}, nil)},
		{name: "malformed", control: store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: `{"text":`}, invalid: true},
		{name: "corrupted", control: store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: `{"text":"hi"}`, Corrupted: true}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := DecodeTurnControl(tc.control); (err != nil) != tc.invalid {
				t.Fatalf("decode queued control: %v", err)
			}
			got, ok := TurnStarterSource(tc.control, revision)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("TurnStarterSource = (%q, %t), want %q", got, ok, tc.want)
			}
		})
	}
}
