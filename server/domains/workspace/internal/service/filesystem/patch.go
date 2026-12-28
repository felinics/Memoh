package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ApplyPatch uses the caller and directory chain of this open file system.
// Never fall back to individual file calls after dispatch.
func (f *Files) ApplyPatch(ctx context.Context, input string) (*patch.Result, error) {
	r, err := f.do(ctx, Request{Action: ApplyPatch, Data: []byte(input)})
	if err != nil {
		if errors.Is(err, fs.ErrInvalid) {
			return nil, errors.Join(patch.ErrInvalid, err)
		}
		return nil, err
	}
	return r.Patch, r.PatchError
}

func (f *Files) sendPatch(ctx context.Context, target shared.Machine, req Request, scope domain.Caller, principal uuid.UUID, verify func(context.Context) error) (Result, error) {
	if verify != nil {
		if err := verify(ctx); err != nil {
			return Result{}, err
		}
	}
	r, err := f.link.FileCall(ctx, target, req)
	result, replyErr := r.patchReply(string(req.Data), err)
	if isOfflineBeforeDispatch(replyErr) {
		if f.base.Enabled(ctx, f.tenant) != nil || (verify != nil && verify(ctx) != nil) || ctx.Err() != nil {
			return Result{}, public.ErrOutcomeUnknown
		}
		return Result{}, replyErr
	}
	// Keep the exact target through delivery. A stale reply proves neither
	// failure nor that no edits were made. Check the lease after lock waits.
	if f.checkActive(ctx, target, &req, scope, principal) != nil || f.base.Enabled(ctx, f.tenant) != nil ||
		(verify != nil && verify(ctx) != nil) || ctx.Err() != nil {
		return Result{}, public.ErrOutcomeUnknown
	}
	return result, replyErr
}

// ApplyClientPatch authorizes only one mutation, never an open file handle.
// Its caller has resolved the actor and pinned the original access revision.
func ApplyClientPatch(ctx context.Context, base *shared.Base, link ClientLink, call sessionpub.Invocation, access shared.ForwardAccess, intent sessionpub.PatchIntent, verify func(context.Context) error) (*patch.Result, error) {
	res, _, _, err := ApplyClientPatchAttempt(ctx, base, link, call, access, intent, verify)
	return res, err
}

// ApplyClientPatchAttempt runs one patch attempt and reports whether the
// target went offline or rotated generations before any claim or dispatch.
func ApplyClientPatchAttempt(
	ctx context.Context,
	base *shared.Base,
	link ClientLink,
	call sessionpub.Invocation,
	access shared.ForwardAccess,
	intent sessionpub.PatchIntent,
	verify func(context.Context) error,
) (*patch.Result, shared.Route, bool, error) {
	if _, login := authctx.FromContext(ctx); login || !call.Valid() || !access.ValidClientScope() || access.Tenant != call.TenantID || access.Principal != intent.ActorID ||
		verify == nil || link == nil {
		return nil, shared.Route{}, false, shared.Forbidden()
	}
	req := Request{
		Action: ApplyPatch, Directories: []string{intent.Directory}, Data: []byte(intent.Patch),
		ClientPatch: &call, ClientAccess: access, AccessRevision: access.Revision,
	}
	if err := req.Validate(); err != nil {
		return nil, shared.Route{}, false, err
	}
	f := Files{base: base, link: link, tenant: access.Tenant, workspace: call.WorkspaceID, run: &domain.Run{}}
	if err := f.run.BindRegistration(access.Revision); err != nil {
		return nil, shared.Route{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	target, err := link.ClientMachine(ctx, call.WorkspaceID, access)
	if err != nil {
		return nil, shared.Route{}, isOfflineBeforeDispatch(err), err
	}
	r, err := f.dispatch(ctx, target, req, access.Scope, access.Principal, verify)
	if err != nil {
		return nil, target.Route(), isOfflineBeforeDispatch(err), err
	}
	// A valid reply reports business failures in the changes themselves.
	// Only the Go file API receives the underlying file error.
	return r.Patch, target.Route(), false, nil
}

func isOfflineBeforeDispatch(err error) bool {
	if err == nil || errors.Is(err, public.ErrOutcomeUnknown) {
		return false
	}
	return errors.Is(err, public.ErrWorkspaceOffline) || errors.Is(err, public.ErrWorkspaceRestarted)
}

// Only a refusal before FileCall can identify the first step as rejected.
// Preserve the original authorization code for callers of the Go API.
func (r Request) accessError(err error) error {
	if r.Action == ApplyPatch && !errors.Is(err, public.ErrOutcomeUnknown) {
		if denied, ok := errors.AsType[*apperr.Error](err); ok && denied.Kind == apperr.KindPermissionDenied {
			return errors.Join(fs.ErrPermission, err)
		}
	}
	return err
}

func (r Result) patchReply(input string, err error) (Result, error) {
	if r.Data != nil || r.Entries != nil || r.Path != "" || r.NextCursor != "" || r.Revision != "" || r.Info != (public.FileInfo{}) {
		return Result{}, public.ErrOutcomeUnknown
	}
	if err != nil && r.Patch == nil && r.PatchError == nil {
		return Result{}, err
	}
	if err != nil || r.Patch == nil || !r.Patch.Matches(input) {
		return Result{}, public.ErrOutcomeUnknown
	}
	return r.patchOutcome()
}

func (r Result) patchOutcome() (Result, error) {
	for _, change := range r.Patch.Changes {
		switch change.Status {
		case patch.Conflict:
			r.PatchError = errors.Join(patch.ErrConflict, r.PatchError)
		case patch.Unknown:
			r.PatchError = public.ErrOutcomeUnknown
		case patch.Rejected:
			if errors.Is(r.PatchError, fs.ErrInvalid) {
				r.PatchError = errors.Join(patch.ErrInvalid, r.PatchError)
			} else if r.PatchError == nil {
				r.PatchError = public.ErrFileIO
			}
		default:
			continue
		}
		return r, nil
	}
	if r.PatchError != nil {
		return Result{}, public.ErrOutcomeUnknown
	}
	return r, nil
}
