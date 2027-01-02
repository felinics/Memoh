package link

import (
	"context"
	"errors"
	"sync"
	"time"
	"uuid"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	callLifetime  = 15 * time.Second
	callClockSkew = time.Second
	maxLiveCalls  = 16384
)

type holderCall struct {
	ID          uuid.UUID
	Expires     int64
	Access      shared.ForwardAccess
	ActorType   string
	Execution   domain.ExecutionID
	ProcessBoot uint64
	Payload     holderPayload
}

type holderPayload interface {
	replyScope() string
}

type (
	holderProbe            struct{}
	holderRefreshExecutors struct{}
	holderKill             struct{}
	holderInput            process.WriteRequest
	holderOutput           process.ReadOutputRequest
)

type holderFile struct {
	Request     files.Request
	ClientPatch *agentsessionpublic.Invocation
	ContextRead bool
	ToolRead    bool
}

type holderReply struct {
	Status      string
	Environment public.EnvironmentInfo
	CLI         bool
	ACP         bool
	Outcome     domain.WriteOutcome
	Output      domain.OutputChunk
	File        files.Result
}

type callWindow struct {
	mu    sync.Mutex
	seen  map[uuid.UUID]int64
	sweep int64
}

func (w *callWindow) take(id uuid.UUID, expires int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().UnixMilli()
	if id == uuid.Nil() || expires <= now || expires > now+callLifetime.Milliseconds() {
		return false
	}
	if w.seen == nil {
		w.seen = make(map[uuid.UUID]int64)
	}
	if now >= w.sweep {
		for k, end := range w.seen {
			if end <= now {
				delete(w.seen, k)
			}
		}
		w.sweep = now + 1000
	}
	if _, exists := w.seen[id]; exists || len(w.seen) >= maxLiveCalls {
		return false
	}
	w.seen[id] = expires
	return true
}

func (call holderCall) mutates() bool {
	switch p := call.Payload.(type) {
	case holderInput, holderKill:
		return true
	case holderFile:
		return p.Request.Mutates()
	default:
		return false
	}
}

func callDeadline(ctx context.Context, now time.Time) time.Time {
	deadline := now.Add(callLifetime - callClockSkew)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		return end
	}
	return deadline
}

func (call holderCall) expired(ctx context.Context) bool {
	return ctx.Err() != nil || time.Now().UnixMilli() >= call.Expires
}

func (s Forwarder) exchange(ctx context.Context, route shared.Route, workspace public.WorkspaceID, call holderCall) (holderReply, error) {
	var reply holderReply
	peer := s.Peers[route.Holder]
	if peer == nil || s.Keyring == nil || s.Base == nil || !route.ValidForward() {
		return reply, process.ErrNotConnected
	}
	call.ID = uuid.NewV7()
	deadline := callDeadline(ctx, time.Now())
	call.Expires = deadline.UnixMilli()
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	binding := callBinding(workspace, route)
	sealed, err := sealCall(s.Keyring, call, workspace, route)
	if err != nil || call.expired(ctx) {
		return reply, process.ErrNotConnected
	}
	response, err := peer.ForwardCall(ctx, &forwardingv1.ForwardCallRequest{
		Target: encodeTarget(route, workspace), SealedCall: sealed,
	})
	if err == nil {
		reply, err = openReply(s.Keyring, call, response.GetSealedReply(), binding)
	}
	if err == nil {
		err = call.checkDelivery(ctx, s.Base, workspace, route)
	}
	if err != nil || call.expired(ctx) {
		if call.mutates() {
			return holderReply{}, errors.Join(public.ErrOutcomeUnknown, ctx.Err())
		}
		return holderReply{}, process.ErrNotConnected
	}
	return reply, reply.result()
}

func (s HolderRPC) ForwardCall(ctx context.Context, req *forwardingv1.ForwardCallRequest) (*forwardingv1.ForwardCallResponse, error) {
	route, workspace, valid := decodeTarget(req.GetTarget())
	unavailable := apperr.New(apperr.KindPrecondition, public.CodeDaemonFailed, "holder request unavailable")
	if !valid || !s.accepts(route) || len(req.ProtoReflect().GetUnknown()) != 0 {
		return nil, unavailable
	}
	binding := callBinding(workspace, route)
	call, err := openCall(s.Receiver.Keyring, req.GetSealedCall(), workspace, route)
	if err != nil || !call.matchesRoute(route) {
		return nil, unavailable
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(call.Expires))
	defer cancel()
	c := s.takeCall(ctx, call, route, workspace)
	if c == nil {
		return nil, unavailable
	}
	execution, err := s.Receiver.Executions.CheckLinkTarget(ctx, call.Access, call.target(workspace, route))
	if err != nil || call.expired(ctx) {
		return nil, unavailable
	}
	reply, err := c.executeForward(ctx, execution, call, route)
	if !s.canDeliver(ctx, c, call, route) {
		return nil, unavailable
	}
	reply.setStatus(err)
	sealed, err := sealReply(s.Receiver.Keyring, call, reply, binding)
	if err != nil || call.expired(ctx) {
		return nil, unavailable
	}
	return &forwardingv1.ForwardCallResponse{SealedReply: sealed}, nil
}

func (s HolderRPC) takeCall(ctx context.Context, call holderCall, route shared.Route, workspace public.WorkspaceID) *serverConn {
	c, err := s.Receiver.connection(route, call.Access.Tenant, workspace)
	if err != nil || !c.forwarded.take(call.ID, call.Expires) {
		return nil
	}
	current, found, err := s.Routes.Lookup(ctx, call.Access.Tenant, workspace)
	if err != nil || !found || current != route {
		return nil
	}
	return c
}

func (s HolderRPC) canDeliver(ctx context.Context, c *serverConn, call holderCall, route shared.Route) bool {
	if c.Closed() || ctx.Err() != nil || c.forwardRoute(s.Receiver.Holder) != route {
		return false
	}
	t, err := c.checkTarget(ctx, call.Access, call.target(public.WorkspaceID{}, route))
	return err == nil && call.canReceive(t) && !call.expired(ctx)
}

func (call holderCall) target(workspace public.WorkspaceID, route shared.Route) shared.OperationTarget {
	return shared.OperationTarget{
		Workspace: workspace, Route: route, Execution: call.Execution, ProcessBoot: call.ProcessBoot,
	}
}

func (call holderCall) checkDelivery(ctx context.Context, base *shared.Base, workspace public.WorkspaceID, route shared.Route) error {
	return base.CheckOperation(ctx, call.Access, call.target(workspace, route))
}

func (call holderCall) canReceive(t domain.Execution) bool {
	if p, ok := call.Payload.(holderInput); ok {
		return call.allowsWrite(t, process.WriteRequest(p), false)
	}
	return true
}

func (call holderCall) matchesRoute(route shared.Route) bool {
	return route.ValidForward() && (call.Execution.IsZero() || call.ProcessBoot == route.Start)
}

func (call holderCall) valid(start uint64) bool {
	if call.Access.Tenant == uuid.Nil() || !validCaller(call.Access.Principal, call.ActorType, call.Access.Revision, call.Access.Scope) {
		return false
	}
	switch p := call.Payload.(type) {
	case holderProbe, holderRefreshExecutors:
		return call.Execution.IsZero() && call.ProcessBoot == 0
	case holderFile:
		return call.validFile(p)
	case holderInput:
		if !p.valid() {
			return false
		}
	case holderOutput, holderKill:
	default:
		return false
	}
	return !call.Execution.IsZero() && call.ProcessBoot > 0 && call.ProcessBoot == start && (!call.requiresControl() || call.ActorType != "")
}

func (p holderInput) valid() bool {
	return (len(p.Data) > 0 || p.CloseStdin) && len(p.Data) <= domain.MaxWriteBytes && p.WriteID != uuid.Nil()
}
