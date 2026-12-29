package sessionoperator

import (
	"bytes"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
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
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7()}

	pngBytes := testPNG(t)
	prepared, attachments, err := svc.prepareManagedSubmit(t.Context(), caller, op.ManagedRequest{
		Path:     managedSessionSubmit,
		Message:  "inspect screenshot",
		File:     "shots/ui.png",
		FileName: "ui.png",
		FileData: pngBytes,
		Detail:   media.DetailOriginal,
	})
	if err != nil {
		t.Fatalf("prepareManagedSubmit(image): %v", err)
	}
	if prepared.Message != "inspect screenshot" || len(attachments) != 1 {
		t.Fatalf("unexpected image submit: msg=%q atts=%+v", prepared.Message, attachments)
	}
	att := attachments[0]
	if att.Kind != media.KindImage || att.MIMEType != "image/png" || att.Detail != media.DetailOriginal || att.StorageKey == "" {
		t.Fatalf("unexpected stored image attachment: %+v", att)
	}
	// Verify stored bytes resolve back for model replay and commit parts preserve detail metadata.
	resolved, err := mstore.ResolveBatch(t.Context(), caller.TenantID, []string{att.StorageKey})
	if err != nil || resolved[att.StorageKey] != media.FormatDataURL("image/png", pngBytes) {
		t.Fatalf("ResolveBatch failed: %+v, %v", resolved, err)
	}
	commits := statemachine.UserMessageCommitsWithAttachments(uuid.NewV7().String(), prepared.Message, attachments, nil)
	if len(commits) != 1 {
		t.Fatalf("expected 1 steer commit, got %d", len(commits))
	}
	payload, ok := commits[0].Payload.(domain.UserMessagePayload)
	if !ok || len(payload.Parts) != 2 || payload.Parts[0].Type != domain.MessagePartTypeText ||
		payload.Parts[1].Type != domain.MessagePartTypeImage || payload.Parts[1].StorageKey != att.StorageKey ||
		!bytes.Contains(payload.Parts[1].Metadata, []byte(`"detail":"original"`)) {
		t.Fatalf("unexpected steer payload: %#v", commits[0].Payload)
	}

	// Plain text file without --message steers as plain text (compatible with agent submit --file msg.txt).
	textReq, textAtts, err := svc.prepareManagedSubmit(t.Context(), caller, op.ManagedRequest{
		Path:     managedSubmit,
		File:     "note.txt",
		FileName: "note.txt",
		FileData: []byte("hello from workspace"),
	})
	if err != nil || textReq.Message != "hello from workspace" || len(textAtts) != 0 {
		t.Fatalf("plain text submit: msg=%q atts=%+v err=%v", textReq.Message, textAtts, err)
	}

	// Unsupported binary file must be rejected cleanly.
	if _, _, binErr := svc.prepareManagedSubmit(t.Context(), caller, op.ManagedRequest{
		Path:     managedSessionSubmit,
		File:     "blob.bin",
		FileData: []byte{0x00, 0x01, 0x02, 0x03},
	}); binErr == nil {
		t.Fatal("expected binary blob to be rejected")
	}
}
