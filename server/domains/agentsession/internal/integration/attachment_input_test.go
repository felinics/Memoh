package integration_test

import (
	"bytes"
	"image"
	"image/png"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

// Admission and the worker must agree on input that carries no text, both when
// it creates the session and when it joins a running turn.
func TestAttachmentOnlyOpeningAndFollowUp(t *testing.T) {
	var shot bytes.Buffer
	if err := png.Encode(&shot, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	paused, active, resume := pausedOutput(t, stepFinalText("first"))
	h := newTestAwaitHarness(t, newScriptedModelResolver(paused, stepFinalText("second")), nil)
	conv := uuid.NewV7().String()
	submit := func(clock int64, input op.InputCommand) string {
		t.Helper()
		msg := uuid.NewV7().String()
		input.Attachments = []op.Attachment{{Kind: media.KindImage, Name: "shot.png", URL: media.FormatDataURL("image/png", shot.Bytes())}}
		if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
			TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv,
			MessageID: msg, ExpectedTurnClock: clock, Action: &input,
		}); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	opening := submit(0, op.InputCommand{ProviderID: h.providerID, Model: "mock-model"})
	awaitBarrier(t, active)
	followUp := submit(1, op.InputCommand{Text: " \n"})
	resume()
	h.waitClosed(conv, "both inputs answered", domain.StateStageCompletedSuccess)

	rows := h.recordsOfType(conv, domain.CommitTypeIndexEventSteer)
	if len(rows) != 2 || rows[0].SourceEventID != opening || rows[1].SourceEventID != followUp {
		t.Fatalf("recorded inputs = %+v; want %s, %s", rows, opening, followUp)
	}
	for _, row := range rows {
		parts := awaitCommitPayload[domain.UserMessagePayload](t, row).Parts
		if len(parts) != 1 || parts[0].Type != domain.MessagePartTypeImage || parts[0].Name != "shot.png" {
			t.Errorf("input %s recorded %+v; want only the image", row.SourceEventID, parts)
		}
	}
}
