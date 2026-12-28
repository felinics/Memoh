package clientops

import (
	"context"
	"errors"
	"strings"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

func (h *Handler) ApplyPatch(ctx context.Context, call sessionpub.Invocation) (*patch.Result, error) {
	ctx, cancel, err := h.begin(ctx, call.Valid())
	if err != nil {
		return nil, err
	}
	defer cancel()
	intent, verify, err := h.resolvePatch(ctx, call)
	if err != nil {
		return nil, err
	}
	access := shared.ForwardAccess{Tenant: call.TenantID, Principal: intent.ActorID}
	if _, err = h.authorize(ctx, call.WorkspaceID, &access); err != nil {
		return nil, err
	}
	res, rejected, offlineBeforeDispatch, err := filesystem.ApplyClientPatchAttempt(ctx, h.base, h.files, call, access, intent, verify)
	if err == nil || !offlineBeforeDispatch {
		return res, err
	}
	ready, waitErr := h.waitForReplacement(ctx, call.WorkspaceID, access, rejected, true, verify)
	if waitErr != nil {
		return nil, waitErr
	}
	if !ready {
		return nil, err
	}
	intent, verify, err = h.resolvePatch(ctx, call)
	if err != nil {
		return nil, err
	}
	access = shared.ForwardAccess{Tenant: call.TenantID, Principal: intent.ActorID}
	if _, err = h.authorize(ctx, call.WorkspaceID, &access); err != nil {
		return nil, err
	}
	res, _, _, err = filesystem.ApplyClientPatchAttempt(ctx, h.base, h.files, call, access, intent, verify)
	return res, err
}

func (h *Handler) resolvePatch(ctx context.Context, call sessionpub.Invocation) (sessionpub.PatchIntent, func(context.Context) error, error) {
	intent, check, err := h.authority.ResolvePatch(ctx, call)
	verify, err := h.guard(intent.ActorID, check, err)
	if err != nil {
		return sessionpub.PatchIntent{}, nil, err
	}
	if strings.TrimSpace(intent.Directory) == "" || intent.Patch == "" || len(intent.Patch) > patch.MaxInputBytes {
		return sessionpub.PatchIntent{}, nil, shared.Forbidden()
	}
	return intent, verify, nil
}

// CheckClientPatch runs under the selected connection's send lock for both
// local and forwarded dispatches. No workspace lock spans a session call.
func (h *Handler) CheckClientPatch(ctx context.Context, call sessionpub.Invocation, access shared.ForwardAccess, workspace public.WorkspaceID, req filesystem.Request, checkTarget func(context.Context) error) error {
	ctx, cancel, err := h.begin(ctx, call.Valid() && checkTarget != nil)
	if err != nil {
		return err
	}
	defer cancel()
	if call.WorkspaceID != workspace || call.TenantID != access.Tenant || !validPatchRequest(access, req) {
		return shared.Forbidden()
	}
	intent, verify, err := h.resolvePatch(ctx, call)
	if err != nil || intent.ActorID != access.Principal || intent.Directory != req.Directories[0] || intent.Patch != string(req.Data) {
		return shared.Forbidden()
	}
	check := func() error {
		if targetErr := checkTarget(ctx); targetErr != nil {
			return targetErr
		}
		return verify(ctx)
	}
	if err = check(); err != nil {
		return err
	}
	// Never release a durable claim, even if the final check or send fails.
	if err = h.authority.ClaimDispatch(ctx, call); err != nil {
		return err
	}
	if err = check(); err != nil {
		return errors.Join(public.ErrOutcomeUnknown, err)
	}
	return nil
}

func validPatchRequest(access shared.ForwardAccess, req filesystem.Request) bool {
	return access.ValidClientScope() && access.Revision == req.AccessRevision &&
		req.Action == filesystem.ApplyPatch && len(req.Directories) == 1 && req.Validate() == nil
}
