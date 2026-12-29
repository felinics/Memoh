package integration_test

import (
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

func TestTerminalOutputKeepsOpeningRevision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int64
		want   string
	}{
		{"during output read", 2, "cd"},
		{"stored EOF after lookup", 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			p.complete(t, domain.ExecutionResult{
				Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(4)),
			})
			ctx := p.initiator(t)
			key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: p.execution.ID}
			reenable := func() {
				for _, change := range []domain.Change{domain.Disable, domain.Enable} {
					if _, err := p.workspaceCase.svc.ChangeWorkspace(tenantMember(t.Context(), p.tenantID), p.ID, change, ""); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.want == "" {
				p.link.eof = true
				tx := p.svc.Tx
				p.svc.Tx = afterCommit{TenantTransactor: tx, check: func() {
					p.svc.Tx = tx
					reenable()
				}}
			} else {
				p.link.onRead = func() {
					p.link.onRead = nil
					reenable()
				}
			}

			read := func() (public.Output, error) {
				return p.svc.ReadOutput(ctx, key, tc.offset, 2)
			}
			if out, err := read(); !errors.Is(err, public.ErrWorkspaceRestarted) || len(out.Data) != 0 || out.EOF || out.Offset != 0 {
				t.Fatalf("stale output read: %+v, %v", out, err)
			}
			if out, err := read(); err != nil || out.Offset != tc.offset || string(out.Data) != tc.want || !out.EOF {
				t.Fatalf("fresh output read: %+v, %v", out, err)
			}
		})
	}
}

func TestFinishedOutputRequiresOriginalCredentialAtDelivery(t *testing.T) {
	for _, mode := range []string{"range", "truncated tail", "live iterator"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			p.complete(t, domain.ExecutionResult{
				Result: domain.ResultExit, ExitCode: new(int32(17)), StdoutOffset: new(int64(4)),
				OutputMayBeIncomplete: mode == "truncated tail",
			})
			ctx := p.initiator(t)
			key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: p.execution.ID}
			proc := attachProcess(ctx, t, p.svc, p.execution, 2)
			defer proc.Detach()

			if next := p.connectRun(t, "replacement"); next.StartSequence <= p.execution.BootSequence {
				t.Fatal("expected a later machine boot")
			}
			if out, err := p.svc.ReadOutput(ctx, key, 0, 2); err != nil || string(out.Data) != "ab" || out.EOF {
				t.Fatal("could not backfill from the original credential", err)
			}
			reads := 0
			p.link.onRead = func() {
				reads++
				p.revoke(t, p.tenantID, p.workspaceFixture)
			}
			if mode == "live iterator" {
				readProcessFrame(ctx, t, proc, public.ErrAccessRevoked)
			} else if out, err := p.svc.ReadOutput(ctx, key, 2, 2); !errors.Is(err, public.ErrAccessRevoked) || len(out.Data) != 0 || out.EOF || out.Offset != 0 {
				t.Fatal("delivered a revoked output range", err)
			}
			if reads != 1 || proc.Offset() != 2 {
				t.Fatal("revoked read was retried or consumed", reads, proc.Offset())
			}
			if mode == "range" {
				p.link.onRead = func() { t.Fatal("stored EOF contacted the daemon") }
				if out, err := p.svc.ReadOutput(ctx, key, 4, 2); !errors.Is(err, public.ErrAccessRevoked) || out.EOF || len(out.Data) != 0 || out.Offset != 0 {
					t.Fatal("stored EOF bypassed revocation", err)
				}
			}
			if state, err := proc.Wait(ctx); err != nil || state == nil || state.ExitCode != 17 {
				t.Fatal("credential revocation hid a committed exit", err)
			}
		})
	}
}
