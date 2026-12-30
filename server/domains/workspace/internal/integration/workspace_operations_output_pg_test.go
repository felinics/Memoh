package integration_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type pausedClientAccess struct {
	db.TenantTransactor
	entered chan struct{}
	resume  chan struct{}
}

type outputReservation struct {
	request sessionpub.ExecutionRequest
	intent  sessionpub.OutputIntent
}

type outputAuthority struct {
	clientLease[outputReservation]
	gate *pausedClientCheck
}

func (a pausedClientAccess) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	// Delivery now locks the member using MemberTx, not a read-only snapshot.
	if opts != nil && opts.IsoLevel == db.IsoReadCommitted {
		close(a.entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.resume:
		}
	}
	return a.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
}

func pauseFinalClientAccess[R any](t *testing.T, svc *process.Service, gate *pausedClientCheck, done <-chan clientReply[R]) pausedClientAccess {
	t.Helper()
	access := pausedClientAccess{TenantTransactor: svc.Tx, entered: make(chan struct{}), resume: make(chan struct{})}
	svc.Tx = access
	close(gate.resume)
	select {
	case <-access.entered:
	case reply := <-done:
		t.Fatal("operation missed the final workspace check", reply.err)
	}
	return access
}

func reserveOutput(req sessionpub.ExecutionRequest, actor uuid.UUID, offset int64) outputReservation {
	req.InstanceID, req.DispatchID = uuid.NewV7().String(), uuid.NewV7().String()
	return outputReservation{request: req, intent: sessionpub.OutputIntent{ActorID: actor, Offset: offset}}
}

func executionOutput(e domain.Execution, offset int64) outputReservation {
	req := sessionpub.ExecutionRequest{Invocation: clientInvocation(e.TenantID, e.WorkspaceID), ExecutionID: e.ID}
	return reserveOutput(req, e.Initiator, offset)
}

func (a *outputAuthority) ResolveOutput(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.OutputIntent, func(context.Context) error, error) {
	r := a.current.Load()
	verify, err := a.check(ctx, r, req == r.request, a.gate)
	if err != nil {
		return sessionpub.OutputIntent{}, nil, err
	}
	return r.intent, verify, nil
}

func emptyOutput(got sessionpub.OutputResult) bool {
	return reflect.DeepEqual(got, sessionpub.OutputResult{})
}

func TestWorkspaceOperationOutputStates(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	r := executionOutput(p.execution, 4)
	var authority outputAuthority
	operations := clientops.New(p.svc, nil, &authority)
	read := func(phase public.ExecutionPhase) sessionpub.ClientOutput {
		t.Helper()
		authority.publish(r)
		got, err := operations.ReadOutput(t.Context(), r.request)
		if err != nil || got.Execution.ExecutionID != r.request.ExecutionID || got.Execution.Phase != phase || !got.Output.Valid() {
			t.Fatalf("invalid output receipt for %s: %v", phase, err)
		}
		if phase == public.ExecutionPhaseFinished && (got.Execution.ExitCode == nil || *got.Execution.ExitCode != 9) {
			t.Fatal("an output gap changed the exit code")
		}
		return got.Output
	}
	got := read(public.ExecutionPhaseRunning)
	if x := got.Stdout; x.NextOffset != 4 || x.Offset != 4 || x.EOF || x.Truncated || x.Lost || x.Unavailable {
		t.Fatal("a temporary empty or short read was mistaken for a final range")
	}
	p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(9)), StdoutOffset: new(int64(4)), OutputMayBeIncomplete: true})
	r.intent.Offset = 2
	p.link.readErr = errors.New("temporary read failure")
	got = read(public.ExecutionPhaseFinished)
	if !got.Stdout.Unavailable || got.Stdout.NextOffset != 2 {
		t.Fatal("read failure did not preserve the cursor")
	}
	p.link.readErr = nil
	r.intent.Offset = math.MaxInt64
	got = read(public.ExecutionPhaseFinished)
	if !got.Stdout.Unavailable || got.Stdout.NextOffset != math.MaxInt64 {
		t.Fatal("unreadable offset wrapped or advanced")
	}
	if len(p.daemon.spawns) != 1 || len(p.daemon.kills)+len(p.daemon.writes) != 0 {
		t.Fatal("reading output mutated the process")
	}
}

func TestWorkspaceOperationOutputRejectsStaleAccess(t *testing.T) {
	for _, change := range []string{"worker", "finished credential", "denied range", "changed source", "foreign actor", "negative offset"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			r := executionOutput(p.execution, 0)
			if change == "finished credential" {
				p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(4))})
			}
			if change == "foreign actor" {
				r.intent.ActorID = uuid.NewV7()
			}
			if change == "negative offset" {
				r.intent.Offset = -1
			}
			var authority outputAuthority
			authority.publish(r)
			reads := 0
			p.link.onRead = func() {
				reads++
				switch change {
				case "worker":
					next := r
					next.request.WorkerFence = strings.Repeat("b", 64)
					authority.publish(next)
				case "finished credential":
					_, err := p.workspaceCase.svc.RevokeCredential(tenantMember(t.Context(), p.tenantID), credential.RevokeCredentialInput{TenantID: p.tenantID, CredentialID: p.credentialID})
					if err != nil {
						t.Fatal(err)
					}
				case "denied range":
					p.link.readErr = shared.Forbidden()
				case "changed source":
					p.link.readErr = process.ErrBootChanged
				}
			}
			got, err := clientops.New(p.svc, nil, &authority).ReadOutput(t.Context(), r.request)
			want := 1
			if change == "foreign actor" || change == "negative offset" {
				want = 0
			}
			if err == nil || !emptyOutput(got) || reads != want {
				t.Fatalf("expected no evidence after %d reads, got %d reads and error %v", want, reads, err)
			}
		})
	}
}

func TestWorkspaceOperationOutputLosesAuthorityDuringFinalAccessCheck(t *testing.T) {
	for _, change := range []string{"worker", "pending instance", "new revision", "membership", "drain"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			r := executionOutput(p.execution, 0)
			reads := 0
			p.link.onRead = func() { reads++ }

			gate := pauseCheck(2)
			authority := &outputAuthority{gate: gate}
			authority.publish(r)
			operations := clientops.New(p.svc, nil, authority)
			done := pauseClientCall(t, gate, operations.ReadOutput, r.request)
			access := pauseFinalClientAccess(t, p.svc, gate, done)
			switch change {
			case "worker":
				r.request.WorkerFence = strings.Repeat("b", 64)
				authority.publish(r)
			case "pending instance":
				r.request.InstanceID = uuid.NewV7().String()
				authority.publish(r)
			case "new revision":
				authority.publish(r)
			case "membership":
				p.tenants.removeMember(p.execution.TenantID, p.execution.Initiator)
			case "drain":
				operations.Drain()
			}
			close(access.resume)
			reply := checkedReply(t, gate, done)
			if reply.err == nil || errors.Is(reply.err, context.DeadlineExceeded) || !emptyOutput(reply.result) || reads != 1 {
				t.Fatalf("expected rejection after one read, got %d reads and error %v", reads, reply.err)
			}
			if change != "drain" {
				_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
			}
			if change != "drain" && change != "membership" && authority.rejected.Load() != 1 {
				t.Fatal("delivery did not check the original session after the workspace wait")
			}
		})
	}
}

func TestWorkspaceOperationOutputAcrossHolders(t *testing.T) {
	t.Parallel()
	const limit = sessionpub.MaxClientOutputBytes
	block := bytes.Repeat([]byte{'x'}, limit)
	srv, remote, peer := startAnsweringClientLink(t, func(cmd *linkv1.Command) *linkv1.CommandReply {
		read := cmd.GetReadOutput()
		switch {
		case read == nil:
			return linkDefaultReply(cmd)
		case read.GetOffset() == 2 && read.GetLimit() == limit:
			return linkOutputReply(block, 2, false)
		case read.GetOffset() == 2+limit && read.GetLimit() == limit:
			return linkOutputReply([]byte("xy"), 2+limit, true)
		default:
			return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_ERROR)
		}
	}, "pty", "exec_v1")
	starts := newStartAuthority(startReservation{})
	local := holderOperations(srv.links, srv.executions, starts)
	for _, caller := range []*process.Service{srv.executions, remote} {
		id := public.NewExecutionID()
		r := reserveClientAttempt(srv.TenantID, srv.WorkspaceID, id)
		starts.publish(r)
		operations := local
		if caller == remote {
			operations = clientops.New(caller, nil, starts)
		}
		if got, err := operations.StartExecution(t.Context(), r.request); err != nil || got.ExecutionID != id || got.Phase != public.ExecutionPhaseRunning || peer.next(t).GetCommand().GetSpawn() == nil {
			t.Fatal("start did not dispatch exactly one command", err)
		}
		stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
		_, err := srv.executions.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, CredentialID: srv.CredentialID, ExecutionID: id, BootSequence: stored.BootSequence, EventID: uuid.NewV7().String(),
			Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(17)), StdoutOffset: new(int64(limit + 4))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, e := operations.InspectExecution(t.Context(), r.request); e != nil || got.ExecutionID != id || got.Phase != public.ExecutionPhaseFinished {
			t.Fatal("inspection consumed output or lost the result", e)
		}
		var authority outputAuthority
		reads := clientops.New(caller, nil, &authority)
		read := func(reservation outputReservation) sessionpub.OutputResult {
			t.Helper()
			authority.publish(reservation)
			got, err := reads.ReadOutput(t.Context(), reservation.request)
			if err != nil || got.Execution.ExecutionID != id || !got.Output.Valid() {
				t.Fatal("unexpected output receipt", err)
			}
			return got
		}
		first := read(reserveOutput(r.request, r.intent.ActorID, 2))
		if first.Execution.Phase != public.ExecutionPhaseFinished || first.Execution.ExitCode == nil || *first.Execution.ExitCode != 17 {
			t.Fatal("the read did not retain the nonzero exit")
		}
		out := first.Output.Stdout
		if !out.Truncated || out.Offset != 2 || out.NextOffset != 2+limit || !bytes.Equal(out.Data, block) {
			t.Fatal("incorrect bounded output")
		}
		next := reserveOutput(r.request, r.intent.ActorID, out.NextOffset)
		tail := read(next).Output
		if !tail.Stdout.EOF || string(tail.Stdout.Data) != "xy" || tail.Stdout.Offset != out.NextOffset {
			t.Fatal("continuation changed a cursor or misreported EOF")
		}
		for range 2 {
			if cmd := peer.next(t).GetCommand(); cmd.GetExecutionId() != id.String() || cmd.GetReadOutput() == nil {
				t.Fatal("a read targeted a different execution or repeated the start")
			}
		}
		gate := pauseCheck(2)
		authority.gate = gate
		done := pauseClientCall(t, gate, reads.ReadOutput, next.request)
		srv.tenants.removeMember(stored.TenantID, stored.Initiator)
		close(gate.resume)
		reply := checkedReply(t, gate, done)
		if reply.err == nil || !emptyOutput(reply.result) {
			t.Fatal("delivery ignored revocation during the worker check")
		}
		if cmd := peer.next(t).GetCommand(); cmd.GetExecutionId() != id.String() || cmd.GetReadOutput().GetOffset() != out.NextOffset {
			t.Fatal("the rejected delivery did not exercise the original link read")
		}
	}
}
