package sessionoperator

import (
	"context"
	"fmt"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// UploadAttachment validates raw attachment bytes and stores them in tenant-isolated media storage,
// or returns a validated inline data URL when object storage is not configured.
func (s *Operator) UploadAttachment(ctx context.Context, in op.UploadAttachmentInput) (op.Attachment, error) {
	if err := authorize(ctx, in.TenantID, in.ActorID); err != nil {
		return op.Attachment{}, err
	}
	validated, err := media.ValidateAttachmentBytes(in.Filename, in.ContentType, in.Data)
	if err != nil {
		return op.Attachment{}, err
	}
	out := op.Attachment{
		Kind:      validated.Kind,
		MIMEType:  validated.MIMEType,
		Name:      validated.Name,
		SizeBytes: validated.SizeBytes,
	}
	if s != nil && s.mediaStore != nil {
		key, putErr := s.mediaStore.Put(ctx, in.TenantID, media.ScopeChat, validated.MIMEType, validated.Data)
		if putErr != nil {
			return op.Attachment{}, putErr
		}
		out.StorageKey = key
		return out, nil
	}
	if len(validated.Data) > media.MaxInlineDataURLBytes {
		return op.Attachment{}, apperr.FieldError(
			public.CodeInvalidInput,
			fmt.Sprintf("attachment exceeds inline maximum size of %d bytes", media.MaxInlineDataURLBytes),
			"data",
			apperr.ViolationMaxValue,
			"attachment is too large for inline upload",
		)
	}
	out.URL = media.FormatDataURL(validated.MIMEType, validated.Data)
	return out, nil
}

// GetAttachment downloads a tenant-owned attachment or read_media image by its canonical storage key.
func (s *Operator) GetAttachment(ctx context.Context, tenant, actor uuid.UUID, storageKey string) (op.AttachmentData, error) {
	if err := authorize(ctx, tenant, actor); err != nil {
		return op.AttachmentData{}, err
	}
	if s == nil || s.mediaStore == nil {
		return op.AttachmentData{}, apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "media storage is not configured")
	}
	_, filename, _, err := media.ValidateTenantKey(tenant, strings.TrimSpace(storageKey))
	if err != nil {
		return op.AttachmentData{}, err
	}
	data, mimeType, err := s.mediaStore.Get(ctx, tenant, strings.TrimSpace(storageKey))
	if err != nil {
		return op.AttachmentData{}, err
	}
	return op.AttachmentData{
		Data:     data,
		MIMEType: mimeType,
		Name:     filename,
	}, nil
}

func (s *Operator) validateSubmittedAttachments(ctx context.Context, tenantID uuid.UUID, raw []op.Attachment) ([]op.Attachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > media.MaxAttachmentsPerMessage {
		return nil, apperr.FieldError(
			public.CodeInvalidInput,
			fmt.Sprintf("at most %d attachments are allowed per message", media.MaxAttachmentsPerMessage),
			"attachments",
			apperr.ViolationMaxLength,
			"too many attachments",
		)
	}
	normalized := make([]op.Attachment, 0, len(raw))
	for _, att := range raw {
		item, err := s.validateOneSubmittedAttachment(ctx, tenantID, att)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, item)
	}
	return normalized, nil
}

func (s *Operator) validateOneSubmittedAttachment(ctx context.Context, tenantID uuid.UUID, att op.Attachment) (op.Attachment, error) {
	storageKey := strings.TrimSpace(att.StorageKey)
	urlVal := strings.TrimSpace(att.URL)
	name := media.SanitizeFilename(att.Name)
	if storageKey != "" {
		return s.validateStoredAttachment(ctx, tenantID, storageKey, urlVal, name, strings.TrimSpace(att.Kind))
	}
	validated, err := media.ParseAndValidateDataURL(urlVal, name, strings.TrimSpace(att.Kind))
	if err != nil {
		return op.Attachment{}, err
	}
	return op.Attachment{
		Kind:      validated.Kind,
		MIMEType:  validated.MIMEType,
		Name:      validated.Name,
		URL:       media.FormatDataURL(validated.MIMEType, validated.Data),
		SizeBytes: validated.SizeBytes,
	}, nil
}

func (s *Operator) validateStoredAttachment(ctx context.Context, tenantID uuid.UUID, storageKey, urlVal, name, declaredKind string) (op.Attachment, error) {
	if urlVal != "" {
		return op.Attachment{}, apperr.FieldError(public.CodeInvalidInput, "attachment must not specify both storage_key and url", "attachments", apperr.ViolationConflict, "specify either storage_key or url")
	}
	if s == nil || s.mediaStore == nil {
		return op.Attachment{}, apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "media storage is not configured")
	}
	scope, _, mimeType, err := media.ValidateTenantKey(tenantID, storageKey)
	if err != nil || scope != media.ScopeChat {
		return op.Attachment{}, apperr.FieldError(public.CodeInvalidInput, "invalid attachment storage_key for current tenant", "attachments", apperr.ViolationInvalidFormat, "invalid storage_key")
	}
	sizeBytes, _, headErr := s.mediaStore.Head(ctx, tenantID, storageKey)
	if headErr != nil {
		return op.Attachment{}, headErr
	}
	kind := media.KindForMIME(mimeType)
	if declaredKind != "" && declaredKind != kind {
		return op.Attachment{}, apperr.FieldError(public.CodeInvalidInput, "attachment kind does not match stored media type", "attachments", apperr.ViolationMismatch, "attachment kind mismatch")
	}
	return op.Attachment{
		Kind:       kind,
		MIMEType:   mimeType,
		Name:       name,
		SizeBytes:  sizeBytes,
		StorageKey: storageKey,
	}, nil
}
