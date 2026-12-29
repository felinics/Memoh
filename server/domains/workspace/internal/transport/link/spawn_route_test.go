package link

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type stubRoutes struct {
	RouteTable
	route shared.Route
	reads int
}

type pausedSpawnRoutes struct {
	stubRoutes
	pauseAt int
	resume  chan struct{}
}

type spawnRouteStore struct {
	*process.Service
	agentsessionpublic.ClientAuthority
	route        shared.Route
	execution    domain.Execution
	startRequest agentsessionpublic.ExecutionRequest
	intent       agentsessionpublic.StartIntent
	calls        atomic.Int32
	verifies     int
	check        func(context.Context) error
}

func (r *stubRoutes) Lookup(_ context.Context, _ uuid.UUID, _ public.WorkspaceID) (shared.Route, bool, error) {
	r.reads++
	return r.route, true, nil
}

func newPausedSpawnRoutes(route shared.Route) *pausedSpawnRoutes {
	return &pausedSpawnRoutes{route: route, pauseAt: 1, resume: make(chan struct{})}
}

func (r *pausedSpawnRoutes) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Route, bool, error) {
	route, found, err := r.stubRoutes.Lookup(ctx, tenant, workspace)
	if r.reads == r.pauseAt {
		select {
		case <-r.resume:
		case <-ctx.Done():
			return shared.Route{}, false, ctx.Err()
		}
	}
	return route, found, err
}

func (s *spawnRouteStore) CheckLinkTarget(ctx context.Context, _ shared.ForwardAccess, _ shared.OperationTarget) (domain.Execution, error) {
	s.calls.Add(1)
	if s.check != nil {
		if err := s.check(ctx); err != nil {
			return domain.Execution{}, err
		}
	}
	return s.execution, nil
}

func (s *spawnRouteStore) ResolveStart(_ context.Context, req agentsessionpublic.ExecutionRequest) (agentsessionpublic.StartIntent, func(context.Context) error, error) {
	if req != s.startRequest {
		return agentsessionpublic.StartIntent{}, nil, shared.Forbidden()
	}
	return s.intent, func(ctx context.Context) error {
		s.verifies++
		if req != s.startRequest {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}

func TestSpawnRechecksAuthorityAfterSharedRouteWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		agent  bool
		change func(*spawnRouteStore)
	}{
		{"unchanged", false, nil},
		{"result recorded", false, func(s *spawnRouteStore) { s.execution.Result = &domain.ExecutionResult{} }},
		{"replacement attempt", false, func(s *spawnRouteStore) { s.execution.CreatedAt = s.execution.CreatedAt.Add(time.Microsecond) }},
		{"access denied", false, func(s *spawnRouteStore) { s.check = func(context.Context) error { return shared.Forbidden() } }},
		{"agent unchanged", true, nil},
		{"worker handoff", true, func(s *spawnRouteStore) { s.startRequest.WorkerFence = strings.Repeat("b", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withLinkPeer(t, func(t *testing.T, c *serverConn, p *linkPeer) {
				t.Helper()
				c.authorize = c.checkOperation
				c.service.Holder = uuid.NewV7()
				c.entry.Assignment.Identity = connection.Identity{TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID}
				route := c.forwardRoute(c.service.Holder)
				execution := domain.Execution{
					ID: domain.NewExecutionID(), TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID,
					Initiator: uuid.NewV7(), InitiatorType: "customer", CredentialID: route.Credential, BootSequence: route.Start,
					SpawnMayHaveBeenSent: true,
				}
				store := &spawnRouteStore{
					Service:   process.New(process.Dependencies{}),
					route:     route,
					execution: execution,
					intent:    agentsessionpublic.StartIntent{ActorID: execution.Initiator, Script: "printf hello", Directory: "project"},
					startRequest: agentsessionpublic.ExecutionRequest{
						Invocation: agentsessionpublic.Invocation{
							TenantID: execution.TenantID, WorkspaceID: execution.WorkspaceID,
							SessionID: agentsessionpublic.NewSessionID(), InstanceID: uuid.NewV7().String(),
							DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
						},
						ExecutionID: execution.ID,
					},
				}
				c.service.executions = store
				handler := clientops.New(store.Service, nil, store)
				defer handler.Drain()
				c.service.SetClientChecks(handler)
				req := process.SpawnRequest{
					TenantID: execution.TenantID, WorkspaceID: execution.WorkspaceID, ExecutionID: execution.ID,
					CredentialID: route.Credential, Epoch: route.Epoch, BootSequence: route.Start,
					Initiator: execution.Initiator, InitiatorType: execution.InitiatorType,
					Scope: domain.Caller{MemberID: execution.Initiator, Session: true},
					Dir:   store.intent.Directory, Script: store.intent.Script,
				}
				if tc.agent {
					start := store.startRequest
					req.ClientStart = &start
				}
				routes := newPausedSpawnRoutes(store.route)
				if tc.agent {
					routes.pauseAt = 2
				}
				c.service.Routes = routes
				done := make(chan error, 1)
				go func() { done <- c.spawn(t.Context(), req, spawnCaller(req, store.route)) }()
				synctest.Wait()
				if routes.reads != routes.pauseAt || store.calls.Load() == 0 || store.verifies != 0 || len(p.commands) != 0 || len(done) != 0 {
					t.Fatal("start did not wait for the shared route after checking the target")
				}
				if tc.change != nil {
					tc.change(store)
				}
				close(routes.resume)
				synctest.Wait()
				if tc.change == nil {
					if len(p.commands) != 1 || (tc.agent && store.verifies != 1) {
						t.Fatal("authorized start was not verified and sent exactly once")
					}
					cmd := <-p.commands
					if cmd.GetSpawn() == nil || cmd.GetExecutionId() != req.ExecutionID.String() {
						t.Fatal("sent a different start")
					}
					reply := statusReply(linkv1.ReplyStatus_REPLY_STATUS_OK)
					reply.CommandId = cmd.GetId()
					deliver(c, c.pending, cmd.GetId(), reply)
					if err := <-done; err != nil {
						t.Fatal(err)
					}
					return
				}
				if len(p.commands) != 0 || len(done) != 1 || !errors.Is(<-done, process.ErrNotSent) || len(c.pending) != 0 || c.Closed() {
					t.Fatalf("stale start was not refused on the original live connection: %d commands, %d pending", len(p.commands), len(c.pending))
				}
			})
		})
	}
}
