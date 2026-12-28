package clientops

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type startAuthority struct {
	sessionpub.ClientAuthority
	request sessionpub.ExecutionRequest
	intent  sessionpub.StartIntent
	stale   bool
}

func (a *startAuthority) ResolveStart(_ context.Context, req sessionpub.ExecutionRequest) (sessionpub.StartIntent, func(context.Context) error, error) {
	if req != a.request {
		return sessionpub.StartIntent{}, nil, shared.Forbidden()
	}
	return a.intent, func(ctx context.Context) error {
		if a.stale {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}

func TestClientStartRequiresOriginalSessionAndPipeCommand(t *testing.T) {
	t.Parallel()
	type start struct {
		request sessionpub.ExecutionRequest
		command shared.SpawnCommand
		attempt domain.Execution
	}
	for name, change := range map[string]func(*start){
		"dispatch":        func(s *start) { s.request.DispatchID = uuid.NewV7().String() },
		"instance":        func(s *start) { s.request.InstanceID = uuid.NewV7().String() },
		"lease":           func(s *start) { s.request.WorkerFence = strings.Repeat("b", 64) },
		"execution":       func(s *start) { s.attempt.ID = domain.NewExecutionID() },
		"workspace":       func(s *start) { s.attempt.WorkspaceID = public.NewWorkspaceID() },
		"tenant":          func(s *start) { s.attempt.TenantID = uuid.NewV7() },
		"member":          func(s *start) { s.command.Scope.MemberID = uuid.NewV7() },
		"no session":      func(s *start) { s.command.Scope.Session = false },
		"initiator":       func(s *start) { s.command.Initiator = uuid.NewV7() },
		"recorded actor":  func(s *start) { s.attempt.Initiator = uuid.NewV7() },
		"machine":         func(s *start) { s.command.InitiatorType, s.attempt.InitiatorType = "machine", "machine" },
		"script":          func(s *start) { s.command.Script += "; pwd" },
		"directory":       func(s *start) { s.command.Dir = "beta" },
		"directory chain": func(s *start) { s.command.Directories = []string{"."} },
		"label":           func(s *start) { s.attempt.DisplayName = "other" },
		"environment":     func(s *start) { s.command.Env = map[string]string{"LANG": "C"} },
		"timeout":         func(s *start) { s.command.TimeoutNanos = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			a, cmd, attempt := pendingStart()
			h := New(nil, nil, a)
			defer h.Drain()
			s := start{request: a.request, command: cmd, attempt: attempt}
			change(&s)
			err := h.CheckClientStart(t.Context(), s.request, s.command, func(context.Context) (domain.Execution, error) {
				return s.attempt, nil
			})
			_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		})
	}
}

func TestClientStartRechecksAttemptAndLeaseBeforeSend(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"original", "missing ID", "replacement", "lease expired"} {
		t.Run(scenario, func(t *testing.T) {
			a, cmd, attempt := pendingStart()
			if scenario == "missing ID" {
				a.request.ExecutionID, attempt.ID = public.ExecutionID{}, public.ExecutionID{}
			}
			h := New(nil, nil, a)
			defer h.Drain()
			checks := 0
			err := h.CheckClientStart(t.Context(), a.request, cmd, func(context.Context) (domain.Execution, error) {
				checks++
				if checks == 2 {
					switch scenario {
					case "replacement":
						attempt.CreatedAt = attempt.CreatedAt.Add(time.Microsecond)
					case "lease expired":
						a.stale = true
					}
				}
				return attempt, nil
			})
			if scenario == "original" {
				if err != nil || checks != 2 {
					t.Fatalf("original start: checks=%d error=%v", checks, err)
				}
				return
			}
			_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
			if scenario == "missing ID" && checks != 0 {
				t.Fatal("checked a target without an execution ID")
			}
		})
	}
}

func pendingStart() (*startAuthority, shared.SpawnCommand, domain.Execution) {
	actor := uuid.NewV7()
	req := sessionpub.ExecutionRequest{
		TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: public.NewWorkspaceID(),
		InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
		ExecutionID: public.NewExecutionID(),
	}
	intent := sessionpub.StartIntent{ActorID: actor, Script: "pwd", Directory: "alpha", DisplayName: " Check "}
	cmd := shared.SpawnCommand{
		Initiator: actor, InitiatorType: string(authctx.PlaneCustomer), Scope: domain.Caller{MemberID: actor, Session: true},
		Script: intent.Script, Dir: intent.Directory,
	}
	attempt := domain.Execution{
		ID: req.ExecutionID, TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, CreatedAt: time.Unix(123, 0),
		CredentialID: domain.NewCredentialID(), BootSequence: 1, Initiator: actor, InitiatorType: cmd.InitiatorType, DisplayName: "Check",
	}
	return &startAuthority{request: req, intent: intent}, cmd, attempt
}
