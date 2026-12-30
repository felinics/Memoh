// Package authority resolves workspace operations without acquiring turn ownership.
package authority

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Resolver reads the current conversation and the live worker fence.
type Resolver struct {
	pool  db.TenantTransactor
	store *store.Store
	turns *store.TurnStore
}

type verifiedBinding struct {
	session   domain.Session
	owner     store.TurnOwner
	directory string
}

type verifiedInvocation struct {
	verifiedBinding
	call domain.PendingToolCall
}

func New(pool db.TenantTransactor, st *store.Store, turns *store.TurnStore) *Resolver {
	return &Resolver{pool: pool, store: st, turns: turns}
}

// ResolveBinding verifies the worker and the user's choice before any tool is pending.
// Workspace checks current membership and reports the available tools.
func (r *Resolver) ResolveBinding(ctx context.Context, req public.BindingRequest) (public.BindingIntent, func(context.Context) error, error) {
	verified, err := r.verifyBinding(ctx, req, nil)
	if err != nil {
		return public.BindingIntent{}, nil, err
	}
	return public.BindingIntent{ActorID: verified.owner.ActorID, Directory: verified.directory}, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
}

func (r *Resolver) ResolveStart(ctx context.Context, req public.ExecutionRequest) (public.StartIntent, func(context.Context) error, error) {
	verified, err := r.verifyExecution(ctx, req, true)
	if err != nil {
		return public.StartIntent{}, nil, err
	}
	intent, err := verified.start()
	if err != nil {
		return public.StartIntent{}, nil, err
	}
	return intent, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
}

func (r *Resolver) ResolveInspect(ctx context.Context, req public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	verified, err := r.verifyExecution(ctx, req, false)
	if err == nil {
		actor, inspectErr := verified.inspect()
		if inspectErr != nil {
			return uuid.Nil(), nil, inspectErr
		}
		return actor, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
	}
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
		return uuid.Nil(), nil, err
	}
	return r.resolveOriginInspect(ctx, req)
}

func (r *Resolver) ResolveInput(ctx context.Context, req public.ExecutionRequest) (public.InputIntent, func(context.Context) error, error) {
	verified, err := r.verifyExecution(ctx, req, true)
	if err != nil {
		return public.InputIntent{}, nil, err
	}
	intent, err := verified.input()
	if err != nil {
		return public.InputIntent{}, nil, err
	}
	return intent, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
}

func (r *Resolver) ResolveOutput(ctx context.Context, req public.ExecutionRequest) (public.OutputIntent, func(context.Context) error, error) {
	verified, err := r.verifyExecution(ctx, req, false)
	if err != nil {
		return public.OutputIntent{}, nil, err
	}
	intent, err := verified.output()
	if err != nil {
		return public.OutputIntent{}, nil, err
	}
	return intent, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
}

func (r *Resolver) ResolveStop(ctx context.Context, req public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	verified, err := r.verifyExecution(ctx, req, true)
	if err != nil {
		return uuid.Nil(), nil, err
	}
	actor, err := verified.stop()
	if err != nil {
		return uuid.Nil(), nil, err
	}
	return actor, r.leaseCheck(verified.session, verified.owner, req.WorkerFence), nil
}

func (r *Resolver) ResolvePatch(ctx context.Context, inv public.Invocation) (public.PatchIntent, func(context.Context) error, error) {
	verified, err := r.verifyInvocation(ctx, inv, true)
	if err != nil {
		return public.PatchIntent{}, nil, err
	}
	intent, err := verified.patch()
	if err != nil {
		return public.PatchIntent{}, nil, err
	}
	return intent, r.leaseCheck(verified.session, verified.owner, inv.WorkerFence), nil
}

// ClaimDispatch consumes the stored invocation, never a reconstruction from the wire.
func (r *Resolver) ClaimDispatch(ctx context.Context, inv public.Invocation) error {
	verified, err := r.verifyInvocation(ctx, inv, true)
	if err != nil {
		return err
	}
	if !verified.call.RequiresDispatchClaim() || verified.call.Kind.ValidateStoredArguments(verified.call.Arguments) != nil {
		return denied()
	}
	err = r.pool.WithinTenantTx(ctx, inv.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return r.store.ClaimDispatch(ctx, tx, verified.session, verified.owner, verified.call)
	})
	if err != nil {
		return authorityError(err)
	}
	// A stop or handoff while waiting for the row lock forfeits the send.
	return r.leaseCheck(verified.session, verified.owner, inv.WorkerFence)(ctx)
}

// resolveOriginInspect authorizes inspecting a settled background execution whose
// original spawn_script reservation enabled notify_on_exit. Pending calls must still
// pass the strict pending-invocation path above.
func (r *Resolver) resolveOriginInspect(ctx context.Context, req public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	if r == nil || r.pool == nil || r.store == nil || r.turns == nil {
		return uuid.Nil(), nil, apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "client authority is not configured")
	}
	if !req.Valid() {
		return uuid.Nil(), nil, denied()
	}
	snapshot, owner, err := r.loadOriginInspectOwner(ctx, req)
	if err != nil {
		return uuid.Nil(), nil, authorityError(err)
	}
	if err := verifyOriginBinding(bindingFor(req.Invocation), owner, snapshot); err != nil {
		return uuid.Nil(), nil, err
	}
	if err := r.verifyOriginLease(ctx, snapshot.Session.TurnOpen, owner); err != nil {
		return uuid.Nil(), nil, authorityError(err)
	}
	return owner.ActorID, r.originLeaseCheck(snapshot.Session, owner, req.WorkerFence), nil
}

func (r *Resolver) loadOriginInspectOwner(ctx context.Context, req public.ExecutionRequest) (store.TurnSnapshotResult, store.TurnOwner, error) {
	var (
		snapshot store.TurnSnapshotResult
		owner    store.TurnOwner
	)
	err := r.pool.WithinTenantRead(ctx, req.TenantID, func(ctx context.Context, reader db.Reader) error {
		var readErr error
		snapshot, readErr = r.store.GetTurnSnapshot(ctx, reader, store.TurnSnapshotParams{
			TenantID: req.TenantID, SessionID: req.SessionID, IncludeSettings: true,
		})
		if readErr != nil {
			return readErr
		}
		if hasPendingInstance(snapshot.State.PendingCalls, req.InstanceID) {
			return denied()
		}
		origin, found, originErr := r.store.FindSessionExecutionOrigin(ctx, reader, snapshot.Session, req.WorkspaceID.String(), req.ExecutionID.String())
		if originErr != nil {
			return originErr
		}
		if !matchesInspectOrigin(origin, found, req) {
			return denied()
		}
		owner, readErr = r.readOriginOwner(ctx, reader, snapshot.Session, req)
		return readErr
	})
	return snapshot, owner, err
}

func (r *Resolver) readOriginOwner(ctx context.Context, reader db.Reader, session domain.Session, req public.ExecutionRequest) (store.TurnOwner, error) {
	if session.TurnOpen {
		return r.store.GetTurnOwner(ctx, reader, session, req.WorkerFence)
	}
	actorID, convID, err := r.store.ManagedAskOwner(ctx, reader, session)
	if err != nil {
		return store.TurnOwner{}, err
	}
	return store.NewOriginTurnOwner(req.TenantID, req.SessionID, actorID, convID, req.WorkerFence), nil
}

func hasPendingInstance(calls []domain.PendingToolCall, instanceID string) bool {
	for _, call := range calls {
		if call.InstanceID == instanceID {
			return true
		}
	}
	return false
}

func matchesInspectOrigin(origin store.ExecutionOwner, found bool, req public.ExecutionRequest) bool {
	return found && origin.NotifyOnExit && origin.InstanceID == req.InstanceID && origin.DispatchID == req.DispatchID
}

func verifyOriginBinding(req public.BindingRequest, owner store.TurnOwner, snapshot store.TurnSnapshotResult) error {
	session := snapshot.Session
	id, err := turncontrol.SessionID(session.TenantID, owner.ActorID, owner.ConversationID.String())
	if err != nil || id != session.ID || session.ID != req.SessionID || session.TenantID != req.TenantID {
		return denied()
	}
	settings, ok := snapshot.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
	if !snapshot.HasSettings || !ok || settings.Cwd == nil || settings.Cwd.Validate() != nil ||
		settings.Cwd.EnvironmentID != req.WorkspaceID.String() || strings.ContainsRune(settings.Cwd.Path, 0) {
		return denied()
	}
	return nil
}

func (r *Resolver) verifyOriginLease(ctx context.Context, turnOpen bool, owner store.TurnOwner) error {
	if turnOpen {
		return r.turns.VerifyTurnLease(ctx, owner)
	}
	return r.turns.VerifyExecutionOriginLease(ctx, owner)
}

func (r *Resolver) originLeaseCheck(session domain.Session, owner store.TurnOwner, workerFence string) func(context.Context) error {
	fence := domain.Session{
		TenantID: session.TenantID, ID: session.ID,
		TurnClock: session.TurnClock, RevertClock: session.RevertClock, CommitSeq: session.CommitSeq,
		TurnOpen: session.TurnOpen,
	}
	return func(ctx context.Context) error {
		err := r.pool.WithinTenantRead(ctx, fence.TenantID, func(ctx context.Context, reader db.Reader) error {
			return r.checkOriginFence(ctx, reader, fence, owner, workerFence)
		})
		if err != nil {
			return authorityError(err)
		}
		return authorityError(r.verifyOriginLease(ctx, fence.TurnOpen, owner))
	}
}

func (r *Resolver) checkOriginFence(ctx context.Context, reader db.Reader, fence domain.Session, owner store.TurnOwner, workerFence string) error {
	if fence.TurnOpen {
		current, err := r.store.GetTurnOwner(ctx, reader, fence, workerFence)
		if err != nil {
			return err
		}
		if current != owner {
			return denied()
		}
		return nil
	}
	baseline, err := r.store.GetSessionBaseline(ctx, reader, fence.TenantID, fence.ID)
	if err != nil {
		return err
	}
	if !baseline.Exists || baseline.TurnOpen || baseline.TurnClock != fence.TurnClock ||
		baseline.RevertClock != fence.RevertClock || baseline.CommitSeq != fence.CommitSeq {
		return denied()
	}
	actorID, convID, err := r.store.ManagedAskOwner(ctx, reader, fence)
	if err != nil {
		return err
	}
	if actorID != owner.ActorID || convID != owner.ConversationID {
		return denied()
	}
	return nil
}

func (r *Resolver) verifyExecution(ctx context.Context, req public.ExecutionRequest, requireOriginal bool) (verifiedInvocation, error) {
	if !req.Valid() {
		return verifiedInvocation{}, denied()
	}
	verified, err := r.verifyInvocation(ctx, req.Invocation, requireOriginal)
	if err != nil {
		return verifiedInvocation{}, err
	}
	if verified.call.ExecutionID != req.ExecutionID.String() {
		return verifiedInvocation{}, denied()
	}
	return verified, nil
}

func (r *Resolver) verifyInvocation(ctx context.Context, inv public.Invocation, requireOriginal bool) (verifiedInvocation, error) {
	if !inv.Valid() {
		return verifiedInvocation{}, denied()
	}
	var call domain.PendingToolCall
	binding, err := r.verifyBinding(ctx, bindingFor(inv), func(ctx context.Context, reader db.Reader, snapshot store.TurnSnapshotResult) error {
		var err error
		call, err = pendingCall(inv, snapshot.State.PendingCalls)
		if err != nil {
			return err
		}
		// Inspection of a stop still requires the original start, but not
		// the lease that bound the stop.
		if call.RequiresExecutionOrigin() {
			if err = requireOrigin(r.store.HasExecutionOrigin(ctx, reader, snapshot.Session, call)); err != nil {
				return err
			}
		}
		// Only the issuing worker can settle a start directly. A successor
		// first converts it to a wait and inspects the original execution.
		if requireOriginal || call.Kind == domain.PendingCallKindStartExecution {
			return requireOrigin(r.store.HasOriginalDispatch(ctx, reader, snapshot, call, inv.WorkerFence))
		}
		return nil
	})
	if err != nil {
		return verifiedInvocation{}, err
	}
	return verifiedInvocation{verifiedBinding: binding, call: call}, nil
}

func (r *Resolver) verifyBinding(ctx context.Context, req public.BindingRequest, check func(context.Context, db.Reader, store.TurnSnapshotResult) error) (verifiedBinding, error) {
	if !req.Valid() {
		return verifiedBinding{}, denied()
	}
	snapshot, owner, err := r.readTurn(ctx, req.TenantID, req.SessionID, req.WorkerFence, check)
	if err != nil {
		return verifiedBinding{}, err
	}
	verified, err := resolveBinding(req, owner, snapshot)
	if err != nil {
		return verifiedBinding{}, err
	}
	if err = r.turns.VerifyTurnLease(ctx, owner); err != nil {
		return verifiedBinding{}, authorityError(err)
	}
	return verified, nil
}

func (r *Resolver) readTurn(ctx context.Context, tenant uuid.UUID, session public.SessionID, fence string, check func(context.Context, db.Reader, store.TurnSnapshotResult) error) (store.TurnSnapshotResult, store.TurnOwner, error) {
	var snapshot store.TurnSnapshotResult
	var owner store.TurnOwner
	if r == nil || r.pool == nil || r.store == nil || r.turns == nil {
		return snapshot, owner, apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "client authority is not configured")
	}
	err := r.pool.WithinTenantRead(ctx, tenant, func(ctx context.Context, reader db.Reader) error {
		var err error
		snapshot, err = r.store.GetTurnSnapshot(ctx, reader, store.TurnSnapshotParams{
			TenantID: tenant, SessionID: session, IncludeSettings: true,
		})
		if err != nil {
			return err
		}
		// Read origins before the final session fence so a revert invalidates both reads.
		if check != nil {
			if err = check(ctx, reader, snapshot); err != nil {
				return err
			}
		}
		owner, err = r.store.GetTurnOwner(ctx, reader, snapshot.Session, fence)
		return err
	})
	return snapshot, owner, authorityError(err)
}

func (r *Resolver) leaseCheck(session domain.Session, owner store.TurnOwner, workerFence string) func(context.Context) error {
	// A fresh resolution could accept the same pending call at a later revision.
	fence := domain.Session{
		TenantID: session.TenantID, ID: session.ID,
		TurnClock: session.TurnClock, RevertClock: session.RevertClock, CommitSeq: session.CommitSeq,
	}
	return func(ctx context.Context) error {
		err := r.pool.WithinTenantRead(ctx, fence.TenantID, func(ctx context.Context, reader db.Reader) error {
			current, err := r.store.GetTurnOwner(ctx, reader, fence, workerFence)
			if err != nil {
				return err
			}
			if current != owner {
				return denied()
			}
			return nil
		})
		if err != nil {
			return authorityError(err)
		}
		return authorityError(r.turns.VerifyTurnLease(ctx, owner))
	}
}

func requireOrigin(found bool, err error) error {
	if err != nil {
		return err
	}
	if !found {
		return denied()
	}
	return nil
}

func authorityError(err error) error {
	if turncontrol.MissingSession(err) || errors.Is(err, store.ErrTurnConflict) || errors.Is(err, store.ErrTurnLeaseLost) {
		return denied()
	}
	return err
}

func bindingFor(inv public.Invocation) public.BindingRequest {
	return public.BindingRequest{TenantID: inv.TenantID, SessionID: inv.SessionID, WorkspaceID: inv.WorkspaceID, WorkerFence: inv.WorkerFence}
}

func resolveBinding(req public.BindingRequest, owner store.TurnOwner, snapshot store.TurnSnapshotResult) (verifiedBinding, error) {
	session := snapshot.Session
	id, err := turncontrol.SessionID(session.TenantID, owner.ActorID, owner.ConversationID.String())
	if err != nil || id != session.ID || session.ID != req.SessionID || session.TenantID != req.TenantID || !session.TurnOpen {
		return verifiedBinding{}, denied()
	}
	settings, ok := snapshot.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
	if !snapshot.HasSettings || !ok || settings.Cwd == nil || settings.Cwd.Validate() != nil ||
		settings.Cwd.EnvironmentID != req.WorkspaceID.String() || strings.ContainsRune(settings.Cwd.Path, 0) {
		return verifiedBinding{}, denied()
	}
	return verifiedBinding{session: session, owner: owner, directory: settings.Cwd.Path}, nil
}

func pendingCall(inv public.Invocation, calls []domain.PendingToolCall) (domain.PendingToolCall, error) {
	for _, call := range calls {
		if call.InstanceID == inv.InstanceID && call.DispatchID == inv.DispatchID &&
			call.WorkspaceID == inv.WorkspaceID.String() && call.Validate() == nil {
			return call, nil
		}
	}
	return domain.PendingToolCall{}, denied()
}

func denied() error {
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace operation is not authorized")
}

func (v verifiedInvocation) start() (public.StartIntent, error) {
	if v.call.Kind != domain.PendingCallKindStartExecution {
		return public.StartIntent{}, denied()
	}
	args, err := ParseStart(v.call.Arguments)
	if err != nil {
		return public.StartIntent{}, denied()
	}
	dir, err := ResolveWorkdir(v.directory, args.Workdir)
	if err != nil {
		return public.StartIntent{}, denied()
	}
	return public.StartIntent{
		ActorID:     v.owner.ActorID,
		Script:      args.Script,
		Interpreter: args.Interpreter,
		TTY:         args.TTY,
		Env:         args.Env,
		Directory:   dir,
		DisplayName: args.Name,
	}, nil
}

func (v verifiedInvocation) input() (public.InputIntent, error) {
	if v.call.Kind != domain.PendingCallKindWriteStdin {
		return public.InputIntent{}, denied()
	}
	args, err := ParseWriteStdin(v.call.Arguments)
	if err != nil || args.ExecutionID != v.call.ExecutionID {
		return public.InputIntent{}, denied()
	}
	return public.InputIntent{ActorID: v.owner.ActorID, Data: []byte(args.Data), CloseStdin: args.CloseStdin}, nil
}

func (v verifiedInvocation) inspect() (uuid.UUID, error) {
	if v.call.Kind == domain.PendingCallKindStopExecution {
		return v.stop()
	}
	if !v.call.IsAwaitCall() {
		return uuid.Nil(), denied()
	}
	// Validate the stored wait arguments without exposing the offset or script.
	if _, err := v.output(); err != nil {
		return uuid.Nil(), err
	}
	return v.owner.ActorID, nil
}

func (v verifiedInvocation) output() (public.OutputIntent, error) {
	intent := public.OutputIntent{ActorID: v.owner.ActorID}
	switch v.call.Kind {
	case domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution:
		if _, err := ParseStart(v.call.Arguments); err != nil {
			return public.OutputIntent{}, denied()
		}
	case domain.PendingCallKindAwaitEvent:
		args, err := ParseAwait(v.call.Arguments)
		if err != nil || args.ExecutionID != v.call.ExecutionID {
			return public.OutputIntent{}, denied()
		}
		intent.Offset = args.Offset
	case domain.PendingCallKindReadOutput:
		args, err := ParseReadOutput(v.call.Arguments)
		if err != nil || args.ExecutionID != v.call.ExecutionID {
			return public.OutputIntent{}, denied()
		}
		intent.Offset = args.Offset
	default:
		return public.OutputIntent{}, denied()
	}
	return intent, nil
}

func (v verifiedInvocation) stop() (uuid.UUID, error) {
	if v.call.Kind != domain.PendingCallKindStopExecution {
		return uuid.Nil(), denied()
	}
	args, err := ParseStop(v.call.Arguments)
	if err != nil || args.ExecutionID != v.call.ExecutionID {
		return uuid.Nil(), denied()
	}
	return v.owner.ActorID, nil
}

func (v verifiedInvocation) patch() (public.PatchIntent, error) {
	if v.call.Kind != domain.PendingCallKindApplyPatch {
		return public.PatchIntent{}, denied()
	}
	text, err := domain.ParsePatchArguments(v.call.Arguments)
	if err != nil {
		return public.PatchIntent{}, denied()
	}
	return public.PatchIntent{ActorID: v.owner.ActorID, Directory: v.directory, Patch: text}, nil
}
