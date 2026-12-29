package sessionoperator

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadAndGetAttachmentTenantIsolation(t *testing.T) {
	t.Parallel()
	st, closeStore, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = closeStore() })

	svc := New(nil, nil, nil, nil, nil).WithMediaStore(media.NewStore(st))
	tenantA, actorA := uuid.NewV7(), uuid.NewV7()
	tenantB, actorB := uuid.NewV7(), uuid.NewV7()
	ctxA := authctx.WithContext(t.Context(), authctxtest.Customer(actorA, tenantA, public.PermChatUse))
	ctxB := authctx.WithContext(t.Context(), authctxtest.Customer(actorB, tenantB, public.PermChatUse))

	pngBytes := testPNG(t)
	att, err := svc.UploadAttachment(ctxA, op.UploadAttachmentInput{
		TenantID:    tenantA,
		ActorID:     actorA,
		Filename:    "../dir/screen.png",
		ContentType: "image/png",
		Data:        pngBytes,
	})
	if err != nil {
		t.Fatalf("UploadAttachment: %v", err)
	}
	if att.Kind != media.KindImage || att.Name != "screen.png" || att.StorageKey == "" || att.URL != "" {
		t.Fatalf("unexpected uploaded attachment: %+v", att)
	}

	got, err := svc.GetAttachment(ctxA, tenantA, actorA, att.StorageKey)
	if err != nil || !bytes.Equal(got.Data, pngBytes) || got.MIMEType != "image/png" {
		t.Fatalf("GetAttachment(owner) = %+v, err=%v", got, err)
	}

	if _, crossErr := svc.GetAttachment(ctxB, tenantB, actorB, att.StorageKey); crossErr == nil {
		t.Fatal("expected cross-tenant GetAttachment to be rejected")
	}

	validated, err := svc.validateSubmittedAttachments(ctxA, tenantA, []op.Attachment{att})
	if err != nil || len(validated) != 1 || validated[0].StorageKey != att.StorageKey {
		t.Fatalf("validateSubmittedAttachments(owner) = %+v, err=%v", validated, err)
	}
	if _, crossErr := svc.validateSubmittedAttachments(ctxB, tenantB, []op.Attachment{att}); crossErr == nil {
		t.Fatal("expected cross-tenant submitted storage_key to be rejected")
	}

	inlineSvc := New(nil, nil, nil, nil, nil)
	inlineAtt, err := inlineSvc.UploadAttachment(ctxA, op.UploadAttachmentInput{
		TenantID:    tenantA,
		ActorID:     actorA,
		Filename:    "inline.png",
		ContentType: "image/png",
		Data:        pngBytes,
	})
	if err != nil || inlineAtt.StorageKey != "" || inlineAtt.URL == "" {
		t.Fatalf("inline UploadAttachment = %+v, err=%v", inlineAtt, err)
	}
	if _, inlineErr := inlineSvc.validateSubmittedAttachments(ctxA, tenantA, []op.Attachment{inlineAtt}); inlineErr != nil {
		t.Fatalf("inline validateSubmittedAttachments: %v", inlineErr)
	}
}
