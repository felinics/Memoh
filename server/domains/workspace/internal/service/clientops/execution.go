package clientops

import (
	"context"
	"maps"
	"strings"
	"unicode/utf8"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (h *Handler) claimOnce(inv sessionpub.Invocation, verify func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := verify(ctx); err != nil {
			return err
		}
		return h.authority.ClaimDispatch(ctx, inv)
	}
}

func (h *Handler) StartExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	ctx, cancel, err := h.begin(ctx, req.Valid() && h.processes != nil)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	defer cancel()
	intent, verify, err := h.resolveStart(ctx, req)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	res, rejected, offlineBeforeDispatch, err := h.processes.StartClientExecutionAttempt(ctx, req, intent, verify, h.claimOnce(req.Invocation, verify))
	if err == nil || !offlineBeforeDispatch {
		return res, err
	}
	access := shared.ForwardAccess{Tenant: req.TenantID, Principal: intent.ActorID}
	ready, waitErr := h.waitForReplacement(ctx, req.WorkspaceID, access, rejected, false, verify)
	if waitErr != nil {
		return sessionpub.ExecutionResult{}, waitErr
	}
	if !ready {
		return sessionpub.ExecutionResult{}, err
	}
	intent, verify, err = h.resolveStart(ctx, req)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	res, _, _, err = h.processes.StartClientExecutionAttempt(ctx, req, intent, verify, h.claimOnce(req.Invocation, verify))
	return res, err
}

func (h *Handler) InspectExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	ctx, cancel, err := h.begin(ctx, req.Valid() && h.processes != nil)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	defer cancel()
	actor, check, err := h.authority.ResolveInspect(ctx, req)
	verify, err := h.guard(actor, check, err)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	return h.processes.InspectClientExecution(ctx, req, actor, verify)
}

func (h *Handler) StopExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	ctx, cancel, err := h.begin(ctx, req.Valid() && h.processes != nil)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	defer cancel()
	actor, check, err := h.authority.ResolveStop(ctx, req)
	verify, err := h.guard(actor, check, err)
	if err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	return h.processes.StopClientExecution(ctx, req, actor, verify, h.claimOnce(req.Invocation, verify))
}

func (h *Handler) WriteStdin(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.InputResult, error) {
	ctx, cancel, err := h.begin(ctx, req.Valid() && h.processes != nil)
	if err != nil {
		return sessionpub.InputResult{}, err
	}
	defer cancel()
	intent, verify, err := h.resolveInput(ctx, req)
	if err != nil {
		return sessionpub.InputResult{}, err
	}
	return h.processes.WriteClientStdin(ctx, req, intent, verify, h.claimOnce(req.Invocation, verify))
}

func (h *Handler) ReadOutput(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
	ctx, cancel, err := h.begin(ctx, req.Valid() && h.processes != nil)
	if err != nil {
		return sessionpub.OutputResult{}, err
	}
	defer cancel()
	intent, check, err := h.authority.ResolveOutput(ctx, req)
	verify, err := h.guard(intent.ActorID, check, err)
	if err != nil {
		return sessionpub.OutputResult{}, err
	}
	return h.processes.ReadClientOutput(ctx, req, intent, verify)
}

func (h *Handler) resolveStart(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.StartIntent, func(context.Context) error, error) {
	intent, check, err := h.authority.ResolveStart(ctx, req)
	verify, err := h.guard(intent.ActorID, check, err)
	if err != nil {
		return sessionpub.StartIntent{}, nil, err
	}
	if strings.TrimSpace(intent.Script) == "" || strings.TrimSpace(intent.Directory) == "" {
		return sessionpub.StartIntent{}, nil, shared.Forbidden()
	}
	return intent, verify, nil
}

func (h *Handler) resolveInput(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.InputIntent, func(context.Context) error, error) {
	intent, check, err := h.authority.ResolveInput(ctx, req)
	verify, err := h.guard(intent.ActorID, check, err)
	if err != nil {
		return sessionpub.InputIntent{}, nil, err
	}
	if (len(intent.Data) == 0 && !intent.CloseStdin) || len(intent.Data) > domain.MaxWriteBytes || !utf8.Valid(intent.Data) {
		return sessionpub.InputIntent{}, nil, shared.Forbidden()
	}
	return intent, verify, nil
}

// CheckClientStart runs under the selected connection's send lock. It verifies
// the original invocation without claiming it again (StartExecution already claimed once).
func (h *Handler) CheckClientStart(ctx context.Context, req sessionpub.ExecutionRequest, cmd shared.SpawnCommand, checkTarget func(context.Context) (domain.Execution, error)) error {
	ctx, cancel, err := h.begin(ctx, req.Valid() && checkTarget != nil)
	if err != nil {
		return err
	}
	defer cancel()
	first, err := checkTarget(ctx)
	if err != nil {
		return err
	}
	if !matchesClientAttempt(req, first) {
		return shared.Forbidden()
	}
	intent, verify, err := h.resolveStart(ctx, req)
	if err != nil || !h.matchesClientCommandOrDerived(ctx, req.TenantID, req.WorkspaceID, intent, first, cmd) {
		return shared.Forbidden()
	}
	current, err := checkTarget(ctx)
	if err != nil {
		return err
	}
	if !first.SameAttempt(current) || !h.matchesClientCommandOrDerived(ctx, req.TenantID, req.WorkspaceID, intent, current, cmd) || verify(ctx) != nil {
		return shared.Forbidden()
	}
	return nil
}

func (h *Handler) matchesClientCommandOrDerived(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, intent sessionpub.StartIntent, t domain.Execution, cmd shared.SpawnCommand) bool {
	if matchesClientCommand(intent, t, cmd) {
		return true
	}
	requested := strings.TrimSpace(intent.Interpreter)
	if requested == "" || h.base == nil || h.base.Store == nil || h.base.Tx == nil {
		return false
	}
	var custom domain.WorkspaceScript
	err := h.base.ReadTx(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		var getErr error
		custom, getErr = h.base.Store.GetWorkspaceScript(rCtx, r, tenant, ws, requested)
		return getErr
	})
	if err != nil {
		return false
	}
	derived := intent
	derived.Interpreter, derived.Script, derived.Env = domain.ApplyDerivedScript(custom, intent.Script, intent.Env)
	return matchesClientCommand(derived, t, cmd)
}

func matchesClientAttempt(req sessionpub.ExecutionRequest, t domain.Execution) bool {
	return req.TenantID == t.TenantID && req.WorkspaceID == t.WorkspaceID && req.ExecutionID == t.ID
}

func matchesClientCommand(intent sessionpub.StartIntent, t domain.Execution, cmd shared.SpawnCommand) bool {
	name, err := domain.ExecutionDisplayName(intent.DisplayName)
	if err != nil || name != t.DisplayName || t.InitiatorType != string(authctx.PlaneCustomer) || intent.ActorID != t.Initiator {
		return false
	}
	return cmd.Scope.Session && cmd.Scope.MemberID == intent.ActorID &&
		cmd.Initiator == t.Initiator && cmd.InitiatorType == t.InitiatorType &&
		cmd.TimeoutNanos == 0 && len(cmd.Directories) == 0 &&
		maps.Equal(cmd.Env, intent.Env) &&
		cmd.Dir == intent.Directory && cmd.Script == intent.Script &&
		cmd.Interpreter == intent.Interpreter && cmd.TTY == intent.TTY
}
