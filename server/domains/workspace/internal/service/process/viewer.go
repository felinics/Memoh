package process

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// ErrInvalidCursor indicates an offset ahead of the live feed.
var ErrInvalidCursor = errors.New("workspace: invalid viewer cursor")

// UpdateViewerInput identifies one authenticated viewer of an interactive terminal.
type UpdateViewerInput struct {
	// TenantID owns the terminal.
	TenantID uuid.UUID
	// TerminalID selects the stored interactive terminal.
	TerminalID domain.TerminalID
	// PrincipalID scopes the client-supplied viewer ID to the verified caller.
	PrincipalID uuid.UUID
	// ViewerID identifies an attachment across its sessions.
	ViewerID uuid.UUID
	// Session increases on each attachment.
	Session int64
	// Seq increases on a change within the session.
	Seq int64
	// Detach ends the attachment.
	Detach bool
	// Size is required except on detach.
	Size domain.PTYSize
}

// ViewerLink handles interactive state on the current daemon connection.
type ViewerLink interface {
	UpdateViewer(context.Context, domain.Terminal, UpdateViewerInput) error
	ReadViewer(context.Context, domain.Terminal, uint64) (domain.ViewerFrame, error)
}

func validateViewer(in UpdateViewerInput) error {
	if in.PrincipalID == uuid.Nil() || in.ViewerID == uuid.Nil() || in.Session < 1 || in.Seq < 1 || (in.Detach && in.Size.Enabled()) || (!in.Detach && !in.Size.Valid()) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid viewer update", "viewer", apperr.ViolationInvalidFormat, "use a viewer identity, positive session and sequence, and a size unless detaching")
	}
	return nil
}

func (s *Service) ReadProcessViewer(ctx context.Context, t domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	if t.AccessRevokedAt != nil {
		return domain.ViewerFrame{}, public.ErrAccessRevoked
	}
	if !t.PTY.Valid() || s.viewers == nil {
		return domain.ViewerFrame{}, interactiveRequired()
	}
	readCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	frame, err := s.viewers.ReadViewer(readCtx, t, after)
	cancel()
	if err != nil {
		return domain.ViewerFrame{}, viewerError(err)
	}
	if err = s.authorizeDelivery(ctx, t); err != nil {
		return domain.ViewerFrame{}, err
	}
	return frame, nil
}

func interactiveRequired() error {
	return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "an interactive terminal is required")
}

func viewerError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrBootChanged):
		return public.ErrWorkspaceRestarted
	case errors.Is(err, ErrInvalidCursor):
		return apperr.FieldError(public.CodeInvalidInput, "invalid cursor", "after_seq", apperr.ViolationInvalidFormat, "cursor is ahead of the viewer feed")
	case hasCode(err, public.CodeNotFound):
		return public.ErrNotFound()
	default:
		return apperr.Wrap(err, apperr.KindDependency, public.CodeDaemonFailed, "viewer request could not be completed")
	}
}

func (s *Service) UpdateProcessViewer(ctx context.Context, t domain.Terminal, in UpdateViewerInput) error {
	if t.AccessRevokedAt != nil {
		return public.ErrAccessRevoked
	}
	if err := validateViewer(in); err != nil {
		return err
	}
	if !t.PTY.Valid() || s.viewers == nil {
		return interactiveRequired()
	}
	in.TerminalID = t.ID
	in.TenantID = t.TenantID
	if t.Result != nil {
		return public.ErrNotFound()
	}
	ctx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	return viewerError(s.viewers.UpdateViewer(ctx, t, in))
}
