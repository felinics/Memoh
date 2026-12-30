package sessionoperator

import (
	"bytes"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func TestPrepareManagedSubmitImageAndFiles(t *testing.T) {
	t.Parallel()
	st, closeStore, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = closeStore() })

	mstore := media.NewStore(st)
	svc := New(nil, nil, nil, nil, nil).WithMediaStore(mstore)
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: workspace.NewExecutionID().String(),
	}

	pngBytes := testPNG(t)
	req := op.ManagedRequest{
		Path:      managedSessionSubmit,
		MessageID: uuid.NewV7().String(),
		Message:   "inspect screenshot",
		File:      "shots/ui.png",
		FileName:  "ui.png",
		FileData:  pngBytes,
		Detail:    media.DetailOriginal,
	}
	cmd, err := svc.prepareManagedSubmit(caller, req, 1, 0)
	if err != nil {
		t.Fatalf("prepareManagedSubmit(image): %v", err)
	}
	if cmd.input.Text != "inspect screenshot" || len(cmd.input.Attachments) != 1 || cmd.input.Attachments[0].StorageKey != "" {
		t.Fatalf("unexpected image submit before admission: %+v", cmd.input)
	}
	if err = svc.persistManagedAttachment(t.Context(), caller.TenantID, &cmd); err != nil {
		t.Fatal(err)
	}
	att := cmd.input.Attachments[0]
	if att.Kind != media.KindImage || att.MIMEType != "image/png" || att.Detail != media.DetailOriginal || att.StorageKey == "" {
		t.Fatalf("unexpected stored image attachment: %+v", att)
	}
	// Verify stored bytes resolve back for model replay. The queued copy must keep
	// the caller's execution and the detail metadata through to the commit.
	resolved, err := mstore.ResolveBatch(t.Context(), caller.TenantID, []string{att.StorageKey})
	if err != nil || resolved[att.StorageKey] != media.FormatDataURL("image/png", pngBytes) {
		t.Fatalf("ResolveBatch failed: %+v, %v", resolved, err)
	}
	retry, err := svc.prepareManagedSubmit(caller, req, 2, 0)
	if err != nil || retry.control.Intent != cmd.control.Intent {
		t.Fatalf("image retry lost its original intent: %v", err)
	}
	for _, change := range []func(*op.ManagedRequest){
		func(r *op.ManagedRequest) { r.Detail = media.DetailHigh },
		func(r *op.ManagedRequest) { r.FileName = "other.png" },
		func(r *op.ManagedRequest) { r.Message = "different" },
	} {
		other := req
		change(&other)
		changed, buildErr := svc.prepareManagedSubmit(caller, other, 1, 0)
		if buildErr != nil || changed.control.Intent == cmd.control.Intent {
			t.Fatalf("image metadata or text change did not produce a distinct intent: %v", buildErr)
		}
	}
	if err = cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text, Attachments: cmd.input.Attachments}); err != nil {
		t.Fatalf("encodeInput: %v", err)
	}
	queued, system, err := turncontrol.DecodeTurnControl(cmd.control)
	if err != nil || system {
		t.Fatalf("DecodeTurnControl: system=%t, %v", system, err)
	}
	commits := statemachine.InputCommits(cmd.control.MessageID, queued.Text, queued.ExecutionID, queued.Attachments, nil)
	if len(commits) != 1 {
		t.Fatalf("expected 1 steer commit, got %d", len(commits))
	}
	payload, ok := commits[0].Payload.(domain.ImEventPayload)
	if !ok || payload.Source != "execution" || payload.EventID != caller.ExecutionID || len(payload.Parts) != 2 || payload.Parts[0].Type != domain.MessagePartTypeText ||
		payload.Parts[1].Type != domain.MessagePartTypeImage || payload.Parts[1].StorageKey != att.StorageKey ||
		!bytes.Contains(payload.Parts[1].Metadata, []byte(`"detail":"original"`)) {
		t.Fatalf("unexpected steer payload: %#v", commits[0].Payload)
	}

	// Plain text file without --message steers as plain text (compatible with agent submit --file msg.txt).
	text, err := svc.prepareManagedSubmit(caller, op.ManagedRequest{
		Path:     managedSubmit,
		File:     "note.txt",
		FileName: "note.txt",
		FileData: []byte("hello from workspace"),
	}, 1, 0)
	if err != nil || text.input.Text != "hello from workspace" || len(text.input.Attachments) != 0 || len(text.managedUpload) != 0 {
		t.Fatalf("plain text submit: input=%+v err=%v", text.input, err)
	}

	// Unsupported binary file must be rejected cleanly.
	if _, binErr := svc.prepareManagedSubmit(caller, op.ManagedRequest{
		Path:     managedSessionSubmit,
		File:     "blob.bin",
		FileData: []byte{0x00, 0x01, 0x02, 0x03},
	}, 1, 0); binErr == nil {
		t.Fatal("expected binary blob to be rejected")
	}
}
