package integration_test

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

func TestRecordExitRejectsReportedLossBeforeStorage(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	record := p.launchExecution(t, p.tenantID, p.ID, domain.NewExecutionID())
	for _, ev := range []string{"", "lost-event"} {
		got, err := p.svc.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID,
			ExecutionID: record.ID, BootSequence: record.BootSequence, EventID: ev,
			Result: domain.ExecutionResult{Result: domain.ResultLost},
		})
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
		if got != (domain.Execution{}) {
			t.Fatal("a reported loss returned an execution")
		}
	}
}

func (p *workspaceCase) requireResultHint(t *testing.T, raw []byte, id domain.ExecutionID) (events.OutboxEventJobArgs, public.ProcessResultAvailableV1) {
	t.Helper()
	var job events.OutboxEventJobArgs
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	if job.EventID == uuid.Nil() || job.EventType != public.EventProcessResultAvailableV1 || job.Source != public.EventSource ||
		job.Subject != p.ID.String() || job.Scope != events.ScopeTenant || job.TenantID != p.tenantID {
		t.Fatalf("wrong notification identity or scope for execution %s: event=%s type=%s source=%s subject=%s scope=%v tenant=%s",
			id, job.EventID, job.EventType, job.Source, job.Subject, job.Scope, job.TenantID)
	}
	var hint public.ProcessResultAvailableV1
	if err := json.Unmarshal(job.Payload, &hint, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	want := public.ProcessResultAvailableV1{TenantID: p.tenantID, WorkspaceID: p.ID.UUID(), ExecutionID: id.String()}
	if hint != want || len(job.Payload) > events.MaxPayloadBytes ||
		!strings.Contains(string(job.Payload), `"execution_id"`) || strings.Contains(string(job.Payload), "failure_reason") {
		t.Fatalf("incorrect result hint for execution %s: %s", id, job.Payload)
	}
	return job, hint
}

func TestExecutionOutcomeMatchesOneDurableNotification(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		result       domain.Result
	}{
		{"loss", "", domain.ResultLost},
		{"short explanation", "shell not found", domain.ResultStartFailed},
		{"long explanation", strings.Repeat("\u65e0\u6cd5\u542f\u52a8", 500), domain.ResultStartFailed},
		{"escaped explanation", strings.Repeat("\"", 2200), domain.ResultStartFailed},
		{"long signal", "", domain.ResultExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse))
			publisher := events.NewTxPublisher(p.jobs)
			svc := process.New(process.Dependencies{
				Base: p.svc.processService.Base, Daemon: p.daemon, Events: publisher,
				Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: p.daemon.routeLookup,
			})
			ws, err := svc.Open(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			proc, err := ws.Command("echo hi").Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			id := proc.ExecutionID()
			proc.Detach()
			spawn := p.daemon.spawns[0]
			if id.IsZero() || id != spawn.ExecutionID {
				t.Fatal("handle and dispatch identified different executions")
			}
			p.requireNoJobs(t)

			report := process.RecordExitInput{
				TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: id, BootSequence: spawn.BootSequence,
				EventID: "final", Result: domain.ExecutionResult{Result: domain.ResultStartFailed, FailureReason: tc.reason},
			}
			if tc.result == domain.ResultExit {
				report.Result = domain.ExecutionResult{
					Result: domain.ResultExit, Signal: strings.Repeat("S", events.MaxPayloadBytes),
					ExitCode: new(int32(143)), StdoutOffset: new(int64(125)), OutputMayBeIncomplete: true,
				}
			}
			if tc.result == domain.ResultLost {
				forceTerminalDue(t, p.redis, p.tenantID, p.ID, id)
				res, sweepErr := p.terminals.Sweep(ctx, terminals.Bucket(p.tenantID, p.ID), 16)
				if sweepErr != nil || len(res.Lost) != 1 {
					t.Fatalf("Sweep lost = (%+v, %v)", res.Lost, sweepErr)
				}
				if err = svc.PublishAndAck(ctx, toTestProcessNotif(res.Lost[0])); err != nil {
					t.Fatal(err)
				}
				report.Result = domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(0))}
				// Late event corrects loss without emitting a second outbox job.
				corrected, recordErr := svc.RecordExit(ctx, report)
				if recordErr != nil || corrected.Result == nil || corrected.Result.Result != domain.ResultExit {
					t.Fatalf("late correction = (%+v, %v)", corrected.Result, recordErr)
				}
			} else {
				for range 2 {
					if _, recordErr := svc.RecordExit(ctx, report); recordErr != nil {
						t.Fatal(recordErr)
					}
				}
			}
			var raw []byte
			var n int
			if err = p.db.OpenSuperuser(t).QueryRow(ctx, `SELECT (SELECT count(*) FROM public.river_job), args FROM public.river_job WHERE kind=$1`, events.OutboxEventJobKind).Scan(&n, &raw); err != nil || n != 1 {
				t.Fatalf("outbox count = %d, %v", n, err)
			}
			_, payload := p.requireResultHint(t, raw, id)
			notified, err := public.ParseExecutionID(payload.ExecutionID)
			if err != nil || notified != id {
				t.Fatal("result event identified another execution", err)
			}
			state, readErr := resultReader(t, ws).ProcessResult(ctx, notified)
			switch tc.result {
			case domain.ResultStartFailed:
				if !errors.Is(readErr, public.ErrStartFailed) || state != nil {
					t.Fatal(state, readErr)
				}
			case domain.ResultLost:
				if readErr != nil || state == nil || state.ExitCode != 0 {
					t.Fatalf("corrected outcome = (%+v, %v), want exit 0", state, readErr)
				}
			case domain.ResultExit:
				if readErr != nil || state == nil || state.ExitCode != 143 || state.Signal != report.Result.Signal || !state.OutputIncomplete {
					t.Fatal(state, readErr)
				}
			default:
				t.Fatalf("unexpected result %s", tc.result)
			}
			if len(p.daemon.spawns) != 1 {
				t.Fatal("result read replayed startup")
			}
		})
	}
}

func TestLossCorrectionPreservesNotificationAndRetention(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	record := p.launchExecution(t, p.tenantID, p.ID, domain.NewExecutionID())
	publisher := events.NewTxPublisher(p.jobs)
	svc := process.New(process.Dependencies{
		Base: p.svc.processService.Base, Daemon: p.daemon, Events: publisher,
		Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: p.daemon.routeLookup,
	})
	forceTerminalDue(t, p.redis, p.tenantID, p.ID, record.ID)
	res, err := p.terminals.Sweep(ctx, terminals.Bucket(p.tenantID, p.ID), 16)
	if err != nil || len(res.Lost) != 1 {
		t.Fatalf("Sweep lost = (%+v, %v)", res.Lost, err)
	}
	if err = svc.PublishAndAck(ctx, toTestProcessNotif(res.Lost[0])); err != nil {
		t.Fatal(err)
	}
	lostRec := p.terminalRecord(t, record.ID)
	if lostRec.State != terminals.StateLost || !lostRec.NotifyAcked {
		t.Fatalf("expected acked loss: %+v", lostRec)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err = svc.RecordExit(ctx, process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID,
		ExecutionID: record.ID, BootSequence: record.BootSequence, EventID: "late",
		Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23))},
	}); err != nil {
		t.Fatalf("late RecordExit: %v", err)
	}
	after := p.terminalRecord(t, record.ID)
	if after.State != terminals.StateFinished || !after.RetainUntil.Equal(lostRec.RetainUntil) || after.NotifyEventID != lostRec.NotifyEventID {
		t.Fatalf("late correction mutated retention or notification: before=%+v after=%+v", lostRec, after)
	}
	var count int
	if err = p.db.OpenSuperuser(t).QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1`, events.OutboxEventJobKind).Scan(&count); err != nil || count != 1 {
		t.Fatalf("outbox count = %d, want 1: %v", count, err)
	}
}
