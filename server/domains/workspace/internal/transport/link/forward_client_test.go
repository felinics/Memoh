package link

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type clientStartStore struct {
	*process.Service
	agentsessionpublic.ClientAuthority
	handler      *clientops.Handler
	route        shared.Route
	pending      string
	execution    domain.Execution
	startRequest agentsessionpublic.ExecutionRequest
	intent       agentsessionpublic.StartIntent
	checks       int
	verifies     int
	waitAt       string
	noVerify     bool
	resume       chan struct{}
}

func (s *clientStartStore) CheckLinkTarget(ctx context.Context, _ shared.ForwardAccess, _ shared.OperationTarget) (domain.Execution, error) {
	if (s.waitAt == "first target" && s.checks == 0) || (s.waitAt == "second target" && s.checks == 1) {
		select {
		case <-ctx.Done():
			return domain.Execution{}, ctx.Err()
		case <-s.resume:
		}
	}
	return s.execution, nil
}

func (s *clientStartStore) ResolveStart(_ context.Context, startRequest agentsessionpublic.ExecutionRequest) (agentsessionpublic.StartIntent, func(context.Context) error, error) {
	s.checks++
	if s.resume != nil && s.waitAt == "" {
		<-s.resume
	}
	if startRequest != s.startRequest || s.pending != "start" {
		return agentsessionpublic.StartIntent{}, nil, shared.Forbidden()
	}
	intent := s.intent
	if s.noVerify {
		return intent, nil, nil
	}
	return intent, func(ctx context.Context) error {
		s.verifies++
		if s.waitAt == "worker fence" {
			<-ctx.Done()
		}
		if s.pending != "start" || s.startRequest != startRequest || s.intent.ActorID != intent.ActorID || s.intent.Script != intent.Script || s.intent.Directory != intent.Directory || s.intent.DisplayName != intent.DisplayName || !maps.Equal(s.intent.Env, intent.Env) {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}

func TestForwardedClientStartRejectsOtherOperations(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		store, ctx, req := clientStartAtHolder(t, c)
		keys, route := forwardingKeys(t), c.forwardRoute(c.service.Holder)
		startRequest := store.startRequest
		job := shared.ForwardedSpawn{
			TenantID: req.TenantID, ExecutionID: req.ExecutionID, Command: req.SpawnCommand,
			ClientStart: &startRequest, ExpiresAt: time.Now().Add(time.Second).UnixMilli(),
		}
		if _, err := SealSpawn(keys, route, req.WorkspaceID, job); err != nil {
			t.Fatal(err)
		}
		keyStart := job
		keyStart.Command.Initiator = uuid.NewV7()
		keyStart.Command.InitiatorType = "machine"
		keyStart.Command.Scope.Session = false
		if wire, err := SealSpawn(keys, route, req.WorkspaceID, keyStart); wire != nil || !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatal("credential inherited a member's session dispatch")
		}
		for name, alter := range map[string]func(*agentsessionpublic.ExecutionRequest){
			"missing execution": func(e *agentsessionpublic.ExecutionRequest) { e.ExecutionID = public.ExecutionID{} },
			"missing session":   func(e *agentsessionpublic.ExecutionRequest) { e.SessionID = agentsessionpublic.SessionID{} },
			"invalid dispatch":  func(e *agentsessionpublic.ExecutionRequest) { e.DispatchID = uuid.NewV4().String() },
			"invalid instance":  func(e *agentsessionpublic.ExecutionRequest) { e.InstanceID = "unbound" },
			"invalid fence":     func(e *agentsessionpublic.ExecutionRequest) { e.WorkerFence = "" },
		} {
			startRequest = store.startRequest
			alter(&startRequest)
			if wire, err := SealSpawn(keys, route, req.WorkspaceID, job); wire != nil || !errors.Is(err, process.ErrCommandUnreadable) {
				t.Fatalf("%s was not rejected as a start: %v", name, err)
			}
			got, err := store.handler.StartExecution(ctx, startRequest)
			if err == nil || got != (agentsessionpublic.ExecutionResult{}) || store.checks != 0 {
				t.Fatalf("%s reached the session or disclosed evidence", name)
			}
		}
		for _, pending := range []string{"", "unknown", "inspect", "read_output", "stop", "apply_patch"} {
			store.pending = pending
			if err := c.spawn(ctx, req, spawnCaller(req, route)); !errors.Is(err, process.ErrNotSent) || len(commands) != 0 {
				t.Fatalf("pending %q accepted as a start: %v", pending, err)
			}
		}
	})
}

func TestForwardedClientStartLosesAuthorityDuringChecks(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"first target", "second target", "worker fence", "handoff"} {
		t.Run(stage, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				store, ctx, req := clientStartAtHolder(t, c)
				store.waitAt = stage
				if stage == "handoff" {
					store.waitAt, store.resume = "second target", make(chan struct{})
				}
				done := make(chan error, 1)
				go func() { done <- c.spawn(ctx, req, spawnCaller(req, store.route)) }()
				synctest.Wait()
				if len(c.pending) != 1 || len(commands) != 0 || len(done) != 0 {
					t.Fatal("start did not block before the transport write")
				}
				if stage == "handoff" {
					store.startRequest.WorkerFence = strings.Repeat("b", 64)
					close(store.resume)
				} else {
					store.handler.Drain()
				}
				synctest.Wait()
				if len(done) != 1 || !errors.Is(<-done, process.ErrNotSent) || ctx.Err() != nil || c.Closed() || len(c.pending)+len(commands) != 0 {
					t.Fatal("holder failed to reject the start independently of the forwarded request")
				}
				if stage == "handoff" && (store.checks != 1 || store.verifies != 1) {
					t.Fatal("holder did not verify the original worker after the lock wait")
				}
			})
		})
	}
}

func TestForwardedClientStartLosesTargetDuringSessionCheck(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"replacement attempt"} {
		t.Run(change, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				store, ctx, req := clientStartAtHolder(t, c)
				store.resume = make(chan struct{})
				done := make(chan error, 1)
				go func() { done <- c.spawn(ctx, req, spawnCaller(req, store.route)) }()
				synctest.Wait()
				if store.checks != 1 || len(commands) != 0 || c.Closed() {
					t.Fatal("start did not wait for the session on the original connection")
				}
				store.execution.CreatedAt = store.execution.CreatedAt.Add(time.Microsecond)
				close(store.resume)
				synctest.Wait()
				if len(commands) != 0 || len(c.pending) != 0 || c.Closed() {
					t.Fatal("holder sent a stale start or mishandled the connection after the session check")
				}
				if err := <-done; !errors.Is(err, process.ErrNotSent) {
					t.Fatalf("start returned %v, want %v", err, process.ErrNotSent)
				}
			})
		})
	}
}

func TestForwardedClientStartRechecksAfterQueue(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"unchanged", "stop", "lease", "command", "directory", "actor", "drain", "unconfigured", "missing verifier"} {
		t.Run(change, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				store, ctx, req := clientStartAtHolder(t, c)
				if change == "unconfigured" {
					c.service.SetClientChecks(nil)
				}
				if change == "unchanged" {
					cmd, err := answerCommand(t, c, commands, statusReply(linkv1.ReplyStatus_REPLY_STATUS_OK), func() error { return c.spawn(ctx, req, spawnCaller(req, store.route)) })
					if err != nil || store.checks != 1 || store.verifies != 1 || cmd.GetSpawn().GetSpec().GetDir() != store.intent.Directory {
						t.Fatal("valid start not delivered once", err)
					}
					return
				}
				c.calling <- struct{}{}
				done := make(chan error, 1)
				go func() { done <- c.spawn(ctx, req, spawnCaller(req, store.route)) }()
				synctest.Wait()
				if len(c.pending) != 1 || store.checks != 0 {
					t.Fatal("start did not queue before the authority check")
				}
				switch change {
				case "stop":
					store.pending = "inspect"
				case "lease":
					store.startRequest.WorkerFence = strings.Repeat("b", 64)
				case "command":
					store.intent.Script = "pwd"
				case "directory":
					store.intent.Directory = "other"
				case "actor":
					store.intent.ActorID = uuid.NewV7()
				case "drain":
					store.handler.Drain()
				case "missing verifier":
					store.noVerify = true
				}
				<-c.calling
				synctest.Wait()
				if len(commands) != 0 || len(c.pending) != 0 || c.Closed() || !errors.Is(<-done, process.ErrNotSent) {
					t.Fatal("stale start reached the daemon, leaked a waiter or closed the link")
				}
			})
		})
	}
}

func clientStartAtHolder(t *testing.T, c *serverConn) (*clientStartStore, context.Context, process.SpawnRequest) {
	t.Helper()
	c.authorize = c.checkOperation
	c.service.Holder = uuid.NewV7()
	c.entry.Assignment.Identity = connection.Identity{TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID}
	route := c.forwardRoute(c.service.Holder)
	execution := domain.Execution{
		ID: domain.NewExecutionID(), TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID, Initiator: uuid.NewV7(),
		InitiatorType: "customer", CredentialID: route.Credential, BootSequence: route.Start, SpawnMayHaveBeenSent: true,
	}
	store := &clientStartStore{
		Service: process.New(process.Dependencies{}), execution: execution,
		intent: agentsessionpublic.StartIntent{ActorID: execution.Initiator, Script: "printf hello", Directory: "project"},
		route:  route, pending: "start",
		startRequest: agentsessionpublic.ExecutionRequest{
			Invocation: agentsessionpublic.Invocation{
				TenantID: execution.TenantID, WorkspaceID: execution.WorkspaceID,
				SessionID: agentsessionpublic.NewSessionID(), InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(),
				WorkerFence: strings.Repeat("a", 64),
			},
			ExecutionID: execution.ID,
		},
	}
	c.service.executions = store
	store.handler = clientops.New(store.Service, nil, store)
	t.Cleanup(store.handler.Drain)
	c.service.SetClientChecks(store.handler)
	job := shared.ForwardedSpawn{
		TenantID: execution.TenantID, ExecutionID: execution.ID, ClientStart: &store.startRequest, ExpiresAt: time.Now().Add(time.Second).UnixMilli(),
		Command: shared.SpawnCommand{
			Initiator: execution.Initiator, InitiatorType: execution.InitiatorType,
			Scope: domain.Caller{MemberID: execution.Initiator, Session: true},
			Dir:   store.intent.Directory, Script: store.intent.Script,
		},
	}
	keys := forwardingKeys(t)
	wire, err := SealSpawn(keys, route, execution.WorkspaceID, job)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(wire)
	if err != nil || bytes.Contains(raw, []byte(store.startRequest.WorkerFence)) || bytes.Contains(raw, []byte(store.startRequest.DispatchID)) {
		t.Fatal("dispatch identity escaped the seal", err)
	}
	opened, err := openSpawn(keys, route, execution.WorkspaceID, wire)
	if err != nil || opened.ClientStart == nil || *opened.ClientStart != store.startRequest {
		t.Fatal("holder lost the original dispatch", err)
	}
	return store, t.Context(), process.SpawnRequest{
		ClientStart: opened.ClientStart,
		TenantID:    execution.TenantID, WorkspaceID: execution.WorkspaceID, ExecutionID: execution.ID, SpawnCommand: opened.Command,
		CredentialID: route.Credential, Epoch: route.Epoch, BootSequence: route.Start,
	}
}
