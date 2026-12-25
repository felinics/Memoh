package integration_test

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

// The caller can correlate a committed event with a query even if it missed the original response.
func TestTerminalOutcomeMatchesOneDurableNotification(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		result       domain.Result
	}{
		{"replacement", "", domain.ResultLost},
		{"short explanation", "shell not found", domain.ResultStartFailed},
		{"long explanation", strings.Repeat("\u65e0\u6cd5\u542f\u52a8", 500), domain.ResultStartFailed},
		{"escaped explanation", strings.Repeat("\"", 2200), domain.ResultStartFailed},
		{"long signal", "", domain.ResultExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermRead, public.PermExecute, public.PermTeam))
			publisher := events.NewTxPublisher(p.jobs)
			p.connections = connection.New(p.connections.Base, publisher)
			p.daemon.bootSequence = p.connectRun(t, "initial").StartSequence
			svc := process.New(process.Dependencies{Base: p.connections.Base, Daemon: p.daemon, Events: publisher, Keyring: p.keyring})
			ws, err := svc.Open(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			proc, err := ws.Command("echo", "hi").Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ref := proc.Ref()
			proc.Detach()
			id := p.daemon.spawns[0].TerminalID
			p.requireNoJobs(t)
			report := process.RecordExitInput{TenantID: p.tenantID, CredentialID: p.credentialID, TerminalID: id, EventID: "final", Result: domain.TerminalResult{Result: domain.ResultStartFailed, FailureReason: tc.reason}}
			if tc.result == domain.ResultExit {
				report.Result = domain.TerminalResult{Result: domain.ResultExit, Signal: strings.Repeat("S", events.MaxPayloadBytes), ExitCode: new(int32(143)), StdoutOffset: new(int64(125)), StderrOffset: new(int64(0)), OutputMayBeIncomplete: true}
			}
			if tc.result == domain.ResultLost {
				snapshot := p.connectRun(t, "replacement")
				for range 2 {
					if _, err = p.connections.Reconcile(ctx, snapshot); err != nil {
						t.Fatal(err)
					}
				}
				report.Result = domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32)}
			}
			for range 2 {
				stored, recordErr := svc.RecordExit(ctx, report)
				if recordErr != nil {
					t.Fatal(recordErr)
				}
				if domain.StoresEvent(stored, report.EventID, report.Result) != (tc.result != domain.ResultLost) {
					t.Fatal("incorrect acknowledgement of the original event")
				}
			}
			got, err := svc.GetTerminal(ctx, process.GetTerminalInput{TenantID: p.tenantID, TerminalID: id})
			if err != nil || got.Result == nil || got.Result.Result != tc.result || got.Result.FailureReason != tc.reason || got.Ref != ref {
				t.Fatalf("stored outcome lost details: %v", err)
			}
			var raw []byte
			var n int
			if err = p.db.OpenSuperuser(t).QueryRow(ctx, `SELECT (SELECT count(*) FROM public.river_job), args FROM public.river_job WHERE kind=$1`, events.OutboxEventJobKind).Scan(&n, &raw); err != nil || n != 1 {
				t.Fatalf("outbox count = %d, %v", n, err)
			}
			var job events.OutboxEventJobArgs
			if err = json.Unmarshal(raw, &job); err != nil {
				t.Fatal(err)
			}
			if job.EventType != public.EventProcessResultAvailableV1 || job.Source != public.EventSource || job.Subject != p.ID.String() || job.TenantID != p.tenantID || job.Scope != events.ScopeTenant {
				t.Fatal("wrong event subject or tenant")
			}
			var payload public.ProcessResultAvailableV1
			if err = json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Ref != ref || payload.WorkspaceID != p.ID.UUID() || payload.TenantID != p.tenantID || len(job.Payload) > events.MaxPayloadBytes || strings.Contains(string(job.Payload), "terminal_id") || strings.Contains(string(job.Payload), "failure_reason") {
				t.Fatalf("incorrect result reference: %s", job.Payload)
			}
			for range 2 {
				state, readErr := resultReader(t, ws).ProcessResult(ctx, payload.Ref)
				switch tc.result {
				case domain.ResultStartFailed:
					if !errors.Is(readErr, public.ErrStartFailed) || state != nil {
						t.Fatal(state, readErr)
					}
				case domain.ResultLost:
					if !errors.Is(readErr, public.ErrOutcomeUnknown) || state != nil {
						t.Fatal(state, readErr)
					}
				case domain.ResultKill, domain.ResultTimeout, domain.ResultDied, domain.ResultCanceled:
					t.Fatalf("unexpected scenario %s", tc.result)
				case domain.ResultExit:
					if readErr != nil || state.ExitCode != 143 || state.Signal != report.Result.Signal || !state.OutputIncomplete || *got.Result.StdoutOffset != 125 || *got.Result.StderrOffset != 0 {
						t.Fatal(state, readErr)
					}
				}
			}
			if len(p.daemon.spawns) != 1 {
				t.Fatal("result read replayed startup")
			}
		})
	}
}
