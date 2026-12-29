package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (p *workspaceCase) dispatchMember(t *testing.T) context.Context {
	t.Helper()
	return authctxtest.WithCustomer(t.Context(), p.memberID, p.tenantID, public.PermUse)
}

func (p *workspaceCase) removeDuringDispatch(t *testing.T, dispatch func() error) {
	t.Helper()
	err := p.whileHolding(t, func(c context.Context, tx db.Tx) error {
		_, err := p.store.LockRegistration(c, tx, p.tenantID, p.ID)
		return err
	}, dispatch, func() { p.tenants.removeMember(p.tenantID, p.memberID) })
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
}

func TestLaunchRechecksMembershipAfterRegistrationLock(t *testing.T) {
	for _, stage := range []string{"insert", "claim", "claim after route lock"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx, cancel := context.WithTimeout(p.dispatchMember(t), 5*time.Second)
			defer cancel()
			id := domain.NewExecutionID()
			var got domain.Execution
			launch := func() error {
				var err error
				got, err = p.svc.Launch(ctx, process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "once"})
				return err
			}
			if stage == "insert" {
				p.removeDuringDispatch(t, launch)
				_, err := p.svc.GetExecutionRecord(tenantMember(t.Context(), p.tenantID), process.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id})
				_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
				if p.events.Len() != 0 {
					t.Fatal("rejected registration published a result")
				}
			} else {
				// Wait for Redis registration so an earlier denial cannot mask a stale claim.
				registered, resume := make(chan struct{}), make(chan struct{})
				gate := hookTerminalStore{TerminalStore: p.termAdapter, afterRegister: func() {
					close(registered)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				}}
				p.svc.processService = process.New(process.Dependencies{
					Base: p.svc.processService.Base, Daemon: p.daemon, Events: p.events,
					Terminals: gate, ToolIndex: p.toolIndex, Routes: p.daemon.routeLookup,
				})
				done := make(chan error, 1)
				go func() { done <- launch() }()
				select {
				case <-registered:
				case err := <-done:
					t.Fatalf("launch ended before registration: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				before := p.storedExecution(t, p.tenantID, id)
				if before.Result != nil || before.SpawnMayHaveBeenSent || before.Initiator != p.memberID {
					t.Fatal("expected an unclaimed attempt by the member")
				}
				claim := func() error {
					close(resume)
					return <-done
				}
				if stage == "claim" {
					p.removeDuringDispatch(t, claim)
				} else {
					p.revokeDuringRouteLock(t, claim)
				}
				final := p.terminalRecord(t, id)
				requireResult(t, final.Execution, domain.ResultStartFailed)
				if !final.SameAttempt(before) || final.SpawnMayHaveBeenSent || final.FinalEventID != "" || final.StartConfirmed ||
					p.events.Len() != 1 || p.resultNotices()[id.String()] != 1 {
					t.Fatal("unsent execution changed identity, gained dispatch evidence or did not settle exactly once")
				}
			}
			if got != (domain.Execution{}) || len(p.daemon.spawns) != 0 {
				t.Fatal("revoked launch returned an execution or sent a command")
			}
			p.requireNoJobs(t)
		})
	}
}

func TestForwardTargetRechecksMembershipAfterRegistrationLock(t *testing.T) {
	for _, action := range []string{"process", "file", "file after disable", "file after reconnect"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			member := p.dispatchMember(t)
			svc := p.svc.processService
			access, err := svc.ForwardAccessFor(member, p.tenantID, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			var target domain.Execution
			if action == "process" {
				target, err = svc.Launch(member, process.LaunchInput{
					TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "cat",
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			route := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
			var got domain.Execution
			check := func() error {
				var checkErr error
				got, checkErr = svc.CheckForwardTarget(t.Context(), access, p.ID, route, target.ID, target.BootSequence)
				return checkErr
			}
			if err = check(); err != nil || got.ID != target.ID {
				t.Fatalf("valid forwarding target rejected: %v", err)
			}
			switch action {
			case "file after disable":
				if _, err = p.svc.ChangeWorkspace(tenantMember(t.Context(), p.tenantID), p.ID, domain.Disable, ""); err != nil {
					t.Fatal(err)
				}
				_ = apperrtest.RequireCode(t, check(), public.CodeWorkspaceDisabled)
			case "file after reconnect":
				p.connect(t)
				if err = check(); !errors.Is(err, public.ErrWorkspaceOffline) {
					t.Fatalf("expected the original connection to be offline: %v", err)
				}
			}
			p.removeDuringDispatch(t, check)
			if got != (domain.Execution{}) {
				t.Fatal("the holder handed out a write target after revocation")
			}
		})
	}
}

func TestClaimFailureCannotReportCustomerStartup(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	p.daemon.spawnErr = public.ErrStartFailed
	h := transport.NewHandler(p.svc, p.svc.processService)
	var before domain.Execution
	p.daemon.onSpawn = func(req process.SpawnRequest) {
		before = p.storedExecution(t, p.tenantID, req.ExecutionID)
	}
	reply, err := h.SpawnProcess(ctx, &pb.SpawnProcessRequest{WorkspaceId: p.ID.String(), Script: "once"})
	_ = apperrtest.RequireCode(t, err, public.CodeStartFailed)
	if reply != nil || before.ID.IsZero() {
		t.Fatalf("unexpected SpawnProcess reply=%v before=%+v err=%v", reply, before, err)
	}
	got := p.storedExecution(t, p.tenantID, before.ID)
	requireResult(t, got, domain.ResultStartFailed)
	if !got.SameAttempt(before) || len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 0 {
		t.Fatal("failed start mutated identity or retried")
	}
	p.requireNoJobs(t)

	// Member can still inspect the failed execution summary from Redis.
	summary, err := p.svc.GetExecution(ctx, p.ID, got.ID.String())
	if err != nil || summary.Phase != public.ExecutionPhaseFinished {
		t.Fatalf("GetExecution after start failure = (%+v, %v)", summary, err)
	}
}
