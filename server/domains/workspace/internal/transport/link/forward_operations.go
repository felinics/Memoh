package link

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	statusConflict    = "conflict"
	statusNotFound    = "not_found"
	statusOffline     = "offline"
	statusUnsupported = "unsupported"
	statusForbidden   = "forbidden"
)

var _ daemon.Forwarder = (*Forwarder)(nil)

var holderErrors = map[string]error{
	statusOffline: process.ErrNotConnected, "run_changed": process.ErrBootChanged,
	"output_lost": public.ErrOutputLost, "unknown": public.ErrOutcomeUnknown, statusUnsupported: public.ErrUnsupported,
	"limit": public.ErrFileLimit, "io": public.ErrFileIO, "absent": fs.ErrNotExist, "exists": fs.ErrExist, "denied": fs.ErrPermission, "invalid": fs.ErrInvalid,
}

func (s Forwarder) Machine(ctx context.Context, route shared.Route, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	if !route.ValidForward() || s.Base == nil {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	access, err := s.Base.ForwardAccessFor(ctx, tenant, workspace)
	if err != nil {
		return shared.Machine{}, err
	}
	return s.probe(ctx, route, workspace, access)
}

func (s Forwarder) ClientMachine(ctx context.Context, route shared.Route, workspace public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	if _, login := authctx.FromContext(ctx); login || workspace.IsZero() || !access.ValidClientScope() || ctx.Err() != nil {
		return shared.Machine{}, shared.Forbidden()
	}
	return s.probe(ctx, route, workspace, access)
}

func (s Forwarder) probe(ctx context.Context, route shared.Route, workspace public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	reply, err := s.exchange(ctx, route, workspace, holderCall{Access: access, Payload: holderProbe{}})
	if err != nil || reply.Environment.Availability != public.Online {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	m := route.Snapshot(access.Tenant, workspace, reply.Environment)
	m.CLI = reply.CLI
	m.ACP = reply.ACP
	return m, nil
}

// RefreshExecutors asks the holding node to re-probe the daemon's builtin executors.
func (s Forwarder) RefreshExecutors(ctx context.Context, route shared.Route, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	if !route.ValidForward() || s.Base == nil {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	access, err := s.Base.ForwardAccessFor(ctx, tenant, workspace)
	if err != nil {
		return shared.Machine{}, err
	}
	reply, err := s.exchange(ctx, route, workspace, holderCall{Access: access, Payload: holderRefreshExecutors{}})
	if err != nil || reply.Environment.Availability != public.Online {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	m := route.Snapshot(access.Tenant, workspace, reply.Environment)
	m.CLI = reply.CLI
	m.ACP = reply.ACP
	return m, nil
}

func (s Forwarder) FileCall(ctx context.Context, target shared.Machine, r files.Request) (files.Result, error) {
	route := target.Route()
	if !route.ValidForward() || s.Base == nil {
		return files.Result{}, public.ErrWorkspaceOffline
	}
	var call holderCall
	var file holderFile
	if isClientFileRequest(r) {
		if !bindClientFileForward(ctx, target, &call, &file, &r) {
			return files.Result{}, shared.Forbidden()
		}
	} else {
		var err error
		call.Access, err = s.Base.ForwardAccessFor(ctx, target.Tenant, target.Workspace)
		if err != nil {
			return files.Result{}, err
		}
	}
	if call.Access.Revision != r.AccessRevision {
		return files.Result{}, public.ErrWorkspaceRestarted
	}
	file.Request = r
	call.Payload = file
	reply, err := s.exchange(ctx, route, target.Workspace, call)
	if errors.Is(err, process.ErrNotConnected) {
		return files.Result{}, public.ErrWorkspaceOffline
	}
	if err != nil {
		return files.Result{}, err
	}
	return reply.File, nil
}

func validClientFile(ctx context.Context, target shared.Machine, r files.Request) bool {
	if _, login := authctx.FromContext(ctx); login || r.ClientAccess.Tenant != target.Tenant || target.Workspace.IsZero() {
		return false
	}
	if r.ContextRead {
		return !r.ToolRead && r.ClientPatch == nil && validContextRead(r.ClientAccess, r)
	}
	if r.ToolRead {
		return r.ClientPatch == nil && validToolRead(r.ClientAccess, r)
	}
	return r.ClientPatch != nil && r.ClientPatch.WorkspaceID == target.Workspace && validPatchDispatch(*r.ClientPatch, r.ClientAccess, r)
}

func isClientFileRequest(r files.Request) bool {
	return r.ContextRead || r.ToolRead || r.ClientPatch != nil || r.ClientAccess != (shared.ForwardAccess{})
}

func bindClientFileForward(ctx context.Context, target shared.Machine, call *holderCall, file *holderFile, r *files.Request) bool {
	if !validClientFile(ctx, target, *r) {
		return false
	}
	call.Access, file.ContextRead, file.ToolRead = r.ClientAccess, r.ContextRead, r.ToolRead
	if r.ClientPatch != nil {
		file.ClientPatch = new(*r.ClientPatch)
	}
	r.ClientAccess, r.ClientPatch, r.ToolRead, r.ContextRead = shared.ForwardAccess{}, nil, false, false
	return true
}

func (s Forwarder) Kill(ctx context.Context, route shared.Route, req process.KillRequest) error {
	call := holderCall{Payload: holderKill{}, Execution: req.ExecutionID, ProcessBoot: req.BootSequence}
	if req.HasClientAccess() {
		access, ok := req.ClientAccess()
		if !ok {
			return apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "invalid stop access")
		}
		if err := s.checkClientRoute(ctx, route, req.CredentialID, call); err != nil {
			return err
		}
		call.Access = access
		_, err := s.exchange(ctx, route, req.WorkspaceID, call)
		return err
	}
	_, err := s.processCall(ctx, route, req.TenantID, req.WorkspaceID, req.BootSequence, req.CredentialID, nil, call)
	return err
}

func (s Forwarder) WriteStdin(ctx context.Context, route shared.Route, req process.WriteRequest) (domain.WriteOutcome, error) {
	call := holderCall{
		ProcessBoot: req.BootSequence,
		Execution:   req.ExecutionID, Payload: holderInput{WriteID: req.WriteID, Data: req.Data, CloseStdin: req.CloseStdin},
	}
	var reply holderReply
	var sendErr error
	if req.HasClientAccess() {
		access, ok := req.ClientAccess()
		if !ok {
			return "", shared.Forbidden()
		}
		if err := s.checkClientRoute(ctx, route, req.CredentialID, call); err != nil {
			return "", err
		}
		call.Access, call.ActorType = access, string(authctx.PlaneCustomer)
		reply, sendErr = s.exchange(ctx, route, req.WorkspaceID, call)
	} else {
		reply, sendErr = s.processCall(ctx, route, req.TenantID, req.WorkspaceID, req.BootSequence, req.CredentialID, &req.AccessRevision, call)
	}
	if errors.Is(sendErr, public.ErrOutcomeUnknown) {
		return domain.WriteUnknown, nil
	}
	return reply.Outcome, sendErr
}

func (s Forwarder) ReadOutput(ctx context.Context, route shared.Route, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	call := holderCall{
		Execution: req.ExecutionID, ProcessBoot: req.BootSequence,
		Payload: holderOutput{Offset: req.Offset, Limit: req.Limit},
	}
	if req.HasClientAccess() {
		access, ok := req.ClientAccess()
		if !ok {
			return domain.OutputChunk{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "invalid output access")
		}
		if err := s.checkClientRoute(ctx, route, req.CredentialID, call); err != nil {
			return domain.OutputChunk{}, err
		}
		call.Access = access
		reply, err := s.exchange(ctx, route, req.WorkspaceID, call)
		return reply.Output, err
	}
	reply, readErr := s.processCall(ctx, route, req.TenantID, req.WorkspaceID, req.BootSequence, req.CredentialID, nil, call)
	return reply.Output, readErr
}

func (s Forwarder) checkClientRoute(ctx context.Context, route shared.Route, credential domain.CredentialID, call holderCall) error {
	if _, login := authctx.FromContext(ctx); login || ctx.Err() != nil {
		return shared.Forbidden()
	}
	return s.checkProcessRoute(route, credential, call)
}

func (s Forwarder) checkProcessRoute(route shared.Route, credential domain.CredentialID, call holderCall) error {
	if s.Base == nil || !route.ValidForward() {
		return process.ErrNotConnected
	}
	if route.Credential != credential || !call.matchesRoute(route) {
		return process.ErrBootChanged
	}
	return nil
}

func (s Forwarder) processCall(ctx context.Context, route shared.Route, tenant uuid.UUID, workspace public.WorkspaceID, boot uint64, credential domain.CredentialID, revision *int64, call holderCall) (holderReply, error) {
	call.ProcessBoot = boot
	if err := s.checkProcessRoute(route, credential, call); err != nil {
		return holderReply{}, err
	}
	access, err := s.Base.ForwardAccessFor(ctx, tenant, workspace)
	if err != nil {
		return holderReply{}, err
	}
	if revision != nil && access.Revision != *revision {
		return holderReply{}, public.ErrWorkspaceRestarted
	}
	call.Access = access
	if call.requiresControl() {
		actor := authctx.ResolveTenantAuditActor(ctx, uuid.Nil())
		if actor.ActorID != call.Access.Principal {
			return holderReply{}, shared.Forbidden()
		}
		call.ActorType = actor.ActorType
	}
	return s.exchange(ctx, route, workspace, call)
}

func (call holderCall) requiresControl() bool {
	_, ok := call.Payload.(holderInput)
	return ok
}

func (c *serverConn) executeForward(ctx context.Context, t domain.Execution, call holderCall, route shared.Route) (holderReply, error) {
	var reply holderReply
	var err error
	switch p := call.Payload.(type) {
	case holderProbe:
		caps := c.Capabilities()
		reply.Environment = caps.Environment()
		reply.CLI = caps.SupportsCLI
		reply.ACP = caps.SupportsACP
	case holderRefreshExecutors:
		if _, probeErr := c.ProbeExecutors(ctx); probeErr != nil {
			err = probeErr
			break
		}
		caps := c.Capabilities()
		reply.Environment = caps.Environment()
		reply.CLI = caps.SupportsCLI
		reply.ACP = caps.SupportsACP
	case holderFile:
		reply.File, err = c.fileCall(ctx, p.Request, call.operation(route, p.Request.AccessRevision))
	case holderKill:
		if t.Result != nil {
			return reply, public.ErrNotFound()
		}
		err = c.Kill(ctx, t.ID, t.BootSequence)
	case holderInput:
		reply.Outcome, err = c.forwardInput(ctx, t, call, route, p)
	case holderOutput:
		reply.Output, err = c.forwardOutput(ctx, t, p)
	default:
		err = public.ErrUnsupported
	}
	return reply, err
}

func (c *serverConn) forwardInput(ctx context.Context, t domain.Execution, call holderCall, route shared.Route, p holderInput) (domain.WriteOutcome, error) {
	req := process.WriteRequest(p)
	if !call.allowsWrite(t, req, true) {
		return "", public.ErrNotFound()
	}
	req.AccessRevision = call.Access.Revision
	req.TenantID, req.WorkspaceID, req.ExecutionID = t.TenantID, t.WorkspaceID, t.ID
	req.CredentialID, req.BootSequence = t.CredentialID, t.BootSequence
	return c.writeStdin(ctx, req, call.operation(route, req.AccessRevision))
}

func (c *serverConn) forwardOutput(ctx context.Context, t domain.Execution, p holderOutput) (domain.OutputChunk, error) {
	if p.Offset < 0 || p.Limit <= 0 || p.Limit > 1<<20 || p.Offset > math.MaxInt64-int64(p.Limit) {
		return domain.OutputChunk{}, fs.ErrInvalid
	}
	req := process.ReadOutputRequest{
		TenantID: t.TenantID, WorkspaceID: t.WorkspaceID, ExecutionID: t.ID,
		CredentialID: t.CredentialID, BootSequence: t.BootSequence,
		Offset: p.Offset, Limit: p.Limit,
	}
	return c.ReadOutput(ctx, req)
}

func (call holderCall) fromInitiator(t domain.Execution) bool {
	return call.Access.Principal != uuid.Nil() && call.Access.Principal == t.Initiator &&
		(call.ActorType == string(authctx.PlaneCustomer) || call.ActorType == string(authctx.PlaneMachine)) && call.ActorType == t.InitiatorType
}

func (r *holderReply) setStatus(err error) {
	if err == nil {
		r.Status = "ok"
		return
	}
	*r = holderReply{Status: "unknown"}
	if errors.Is(err, public.ErrOutcomeUnknown) {
		return
	}
	if errors.Is(err, public.ErrWorkspaceOffline) {
		r.Status = "offline"
		return
	}
	if errors.Is(err, public.ErrRevisionConflict) {
		r.Status = statusConflict
		return
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
		r.Status = statusNotFound
		return
	}
	for code, known := range holderErrors {
		if errors.Is(err, known) {
			r.Status = code
			return
		}
	}
}

func (r *holderReply) result() error {
	switch r.Status {
	case "ok":
		return nil
	case statusNotFound:
		return public.ErrNotFound()
	case statusConflict:
		return public.ErrRevisionConflict
	default:
		if err := holderErrors[r.Status]; err != nil {
			return err
		}
		return public.ErrOutcomeUnknown
	}
}
