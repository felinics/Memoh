package link

import (
	"context"
	"sync/atomic"
	"uuid"

	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ClientChecks revalidates the original dispatch under the holder's send lock.
type ClientChecks interface {
	CheckClientStart(context.Context, agentsessionpublic.ExecutionRequest, shared.SpawnCommand, func(context.Context) (domain.Execution, error)) error
	CheckClientPatch(context.Context, agentsessionpublic.Invocation, shared.ForwardAccess, public.WorkspaceID, files.Request, func(context.Context) error) error
}

type operation struct {
	access      shared.ForwardAccess
	actorType   string
	route       shared.Route
	execution   domain.ExecutionID
	boot        uint64
	spawn       *process.SpawnRequest
	launch      atomic.Pointer[domain.Execution]
	clientStart *agentsessionpublic.ExecutionRequest
	file        *files.Request
	clientPatch *agentsessionpublic.Invocation
	contextRead bool
	toolRead    bool
	write       *process.WriteRequest
	err         error
}

// SetClientChecks installs the connector's guards independently of the result store.
func (s *Service) SetClientChecks(checks ClientChecks) {
	s.clientChecks.Store(&checks)
}

func spawnCaller(req process.SpawnRequest, route shared.Route) *operation {
	return &operation{
		access:    shared.ForwardAccess{Tenant: req.TenantID, Principal: req.Initiator, Scope: req.Scope, Revision: req.AccessRevision},
		actorType: req.InitiatorType, route: route,
	}
}

func (call holderCall) operation(route shared.Route, revision int64) *operation {
	if call.Access.Revision != revision {
		return &operation{err: shared.Forbidden()}
	}
	op := &operation{access: call.Access, actorType: call.ActorType, route: route}
	if file, ok := call.Payload.(holderFile); ok {
		op.clientPatch = file.ClientPatch
		op.contextRead = file.ContextRead
		op.toolRead = file.ToolRead
	}
	return op
}

func (c *serverConn) operation(ctx context.Context, revision int64) *operation {
	op := &operation{}
	if c.entry == nil || c.service.connections == nil {
		op.err = errNotConfigured
		return op
	}
	op.route = c.entry.Route()
	scope, actor, err := shared.ExecutionActor(ctx, c.entry.TenantID)
	if err != nil {
		op.err = shared.Forbidden()
		return op
	}
	op.actorType = actor.ActorType
	op.access = shared.ForwardAccess{Tenant: c.entry.TenantID, Principal: actor.ActorID, Scope: scope, Revision: revision}
	return op
}

func (c *serverConn) checkOperation(ctx context.Context, op *operation, sending bool) error {
	if op.err != nil {
		return op.err
	}
	if !op.validReadMode() {
		return shared.Forbidden()
	}
	if !sending || op.clientStart == nil && op.clientPatch == nil {
		_, err := c.checkOperationTarget(ctx, op, sending)
		return err
	}
	checks := c.service.clientChecks.Load()
	if _, login := authctx.FromContext(ctx); login || checks == nil || *checks == nil || !op.access.ValidClientScope() {
		return shared.Forbidden()
	}
	if op.clientPatch != nil {
		return c.checkClientPatch(ctx, *checks, op)
	}
	return c.checkClientStart(ctx, *checks, op)
}

func (op *operation) validReadMode() bool {
	if op.contextRead && (op.file == nil || !validContextRead(op.access, *op.file)) {
		return false
	}
	if op.toolRead && (op.file == nil || !validToolRead(op.access, *op.file)) {
		return false
	}
	return true
}

func (c *serverConn) checkClientStart(ctx context.Context, checks ClientChecks, op *operation) error {
	if !op.validClientStart() {
		return shared.Forbidden()
	}
	checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	return checks.CheckClientStart(checkCtx, *op.clientStart, op.spawn.SpawnCommand, func(ctx context.Context) (domain.Execution, error) {
		return c.checkOperationTarget(ctx, op, true)
	})
}

func (op *operation) validClientStart() bool {
	start := op.clientStart
	return op.spawn != nil && start.Valid() && start.TenantID == op.access.Tenant && start.WorkspaceID == op.spawn.WorkspaceID &&
		start.ExecutionID == op.execution && op.actorType == string(authctx.PlaneCustomer)
}

func (c *serverConn) checkOperationTarget(ctx context.Context, op *operation, sending bool) (domain.Execution, error) {
	first, err := c.checkOperationSnapshot(ctx, op, sending)
	if err != nil || op.spawn == nil || c.service.Routes == nil {
		return first, err
	}
	if err = c.checkSharedRoute(ctx); err != nil {
		return domain.Execution{}, err
	}
	current, err := c.checkOperationSnapshot(ctx, op, sending)
	if err != nil {
		return domain.Execution{}, err
	}
	if !first.SameAttempt(current) {
		return domain.Execution{}, shared.Forbidden()
	}
	return current, nil
}

func (c *serverConn) checkOperationSnapshot(ctx context.Context, op *operation, sending bool) (domain.Execution, error) {
	if !c.matchesOperation(op) {
		return domain.Execution{}, process.ErrNotConnected
	}
	target := shared.OperationTarget{Route: op.route, Execution: op.execution, ProcessBoot: op.boot}
	t, err := c.checkTarget(ctx, op.access, target)
	if err != nil {
		return domain.Execution{}, err
	}
	if sending && !op.execution.IsZero() && t.Result != nil {
		return domain.Execution{}, public.ErrNotFound()
	}
	if !op.permits(t, sending) {
		return domain.Execution{}, shared.Forbidden()
	}
	return t, nil
}

func (op *operation) permits(t domain.Execution, sending bool) bool {
	actor := holderCall{Access: op.access, ActorType: op.actorType}
	switch {
	case op.spawn != nil:
		return actor.fromInitiator(t) && op.matchesSpawn(t, sending)
	case op.write != nil:
		return actor.allowsWrite(t, *op.write, sending)
	default:
		return op.file != nil && op.execution.IsZero() && op.file.AccessRevision == op.access.Revision
	}
}

func (op *operation) matchesSpawn(t domain.Execution, sending bool) bool {
	req := op.spawn
	if req.Scope != op.access.Scope || req.AccessRevision != op.access.Revision || t.AccessRevokedAt != nil {
		return false
	}
	// A short script can exit and erase its tool proof before Send returns.
	// Bind the reply to the attempt that actually passed the send checks.
	if sending {
		if t.Result != nil || t.ToolRevoked || !process.MatchesSpawnActor(t, req.SpawnCommand, op.clientStart) {
			return false
		}
		if op.launch.CompareAndSwap(nil, &t) {
			return true
		}
	}
	original := op.launch.Load()
	return original != nil && original.SameAttempt(t)
}

func (c *serverConn) matchesOperation(op *operation) bool {
	route := c.entry.Route()
	if op.route.ValidForward() {
		route = c.forwardRoute(c.service.Holder)
	}
	if op.access.Tenant != c.entry.TenantID || op.route != route || (!op.execution.IsZero() && op.boot != route.Start) {
		return false
	}
	if req := op.spawn; req != nil {
		return req.TenantID == op.access.Tenant && req.WorkspaceID == c.entry.WorkspaceID && req.CredentialID == route.Credential && req.Epoch == route.Epoch
	}
	if req := op.write; req != nil {
		return req.TenantID == op.access.Tenant && req.WorkspaceID == c.entry.WorkspaceID
	}
	return true
}

func (call holderCall) allowsWrite(t domain.Execution, req process.WriteRequest, sending bool) bool {
	return holderInput(req).valid() && call.fromInitiator(t) && (!sending || t.Result == nil) && t.AccessRevokedAt == nil
}

func (c *serverConn) checkTarget(ctx context.Context, access shared.ForwardAccess, target shared.OperationTarget) (domain.Execution, error) {
	ctx, err := c.bindPeer(ctx, access.Tenant, &target)
	if err != nil {
		return domain.Execution{}, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	t, err := c.service.executions.CheckLinkTarget(checkCtx, access, target)
	if err = c.checkedPeer(checkCtx, target, err); err != nil {
		return domain.Execution{}, err
	}
	return t, nil
}

func (c *serverConn) bindPeer(ctx context.Context, tenant uuid.UUID, target *shared.OperationTarget) (context.Context, error) {
	entry := c.entry
	if entry.TenantID != tenant || entry.Assignment.Identity.TenantID != tenant || entry.Assignment.Identity.WorkspaceID != entry.WorkspaceID ||
		c.service.executions == nil || c.Closed() || ctx.Err() != nil {
		return ctx, process.ErrNotConnected
	}
	target.Workspace = entry.WorkspaceID
	if entry.CredentialID.IsZero() {
		return ctx, public.ErrWorkspaceOffline
	}
	return ctx, nil
}

func (c *serverConn) checkedPeer(ctx context.Context, target shared.OperationTarget, err error) error {
	if err != nil {
		return err
	}
	if current, _ := c.service.registry.Current(target.Workspace); current != c.entry || c.Closed() || ctx.Err() != nil {
		return process.ErrNotConnected
	}
	return nil
}
