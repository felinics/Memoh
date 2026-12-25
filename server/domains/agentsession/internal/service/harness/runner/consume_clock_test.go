package runner

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestQueuedCommandAfterStoppedTurn(t *testing.T) {
	worker := turn{messageID: "m1", session: domain.Session{TurnClock: 3, TurnOpen: true}}
	followUp := turncontrol.Input{Text: "follow up", Predecessor: worker.messageID}
	message := store.TurnControl{MessageID: "m2", ExpectedTurnClock: worker.session.TurnClock}
	switchModel := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}}
	control := store.TurnControl{MessageID: "switch", ExpectedTurnClock: worker.session.TurnClock}
	if worker.staleCommand(control, switchModel) {
		t.Fatal("switch belongs to the running turn")
	}

	// Stopping m1 leaves both entries queued. Only m2 can start the next turn.
	worker.session.TurnClock++
	if worker.staleCommand(message, followUp) {
		t.Fatal("admitted follow-up was rejected")
	}
	worker.messageID = message.MessageID
	if !worker.staleCommand(control, switchModel) {
		t.Fatal("the old switch would cancel m2")
	}
	if code, join := staleReceipt(*switchModel.Command, nil); code != public.CodeClockConflict || join {
		t.Fatalf("unapplied switch: code=%q join=%t", code, join)
	}
	worker.messageID = control.MessageID
	if worker.staleCommand(control, switchModel) {
		t.Fatal("the command that opened the turn must be replayable")
	}
}

func TestSettledCommandAfterClockAdvance(t *testing.T) {
	resume := turncontrol.Command{Kind: turncontrol.CommandResume}
	accepted := &domain.CommitRecord{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}
	if code, join := staleReceipt(resume, accepted); code != "" || !join {
		t.Fatalf("committed resume: code=%q join=%t", code, join)
	}
	rejected := &domain.CommitRecord{Payload: domain.DiagnosticLogPayload{Code: llm.CodeProviderDisabled}}
	if code, join := staleReceipt(resume, rejected); code != llm.CodeProviderDisabled || join {
		t.Fatalf("rejected resume: code=%q join=%t", code, join)
	}
	progress := turncontrol.Command{Kind: turncontrol.CommandProgress, Text: "working"}
	note := &domain.CommitRecord{Payload: domain.ProgressNotePayload{Message: progress.Text}}
	if code, join := staleReceipt(progress, note); code != "" || join {
		t.Fatalf("committed progress: code=%q join=%t", code, join)
	}
}
