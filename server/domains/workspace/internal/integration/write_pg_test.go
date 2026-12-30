package integration_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// writeReply is what the daemon port returns for one attempt.
type writeReply struct {
	outcome domain.WriteOutcome
	err     error
}

func TestWriteSendsOnceWithoutRetrying(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply    writeReply
		wantErr  error
		wantCode string
	}{
		"applied":          {reply: writeReply{outcome: domain.WriteOK}},
		"not applied":      {reply: writeReply{outcome: domain.WriteFailed}, wantErr: io.ErrClosedPipe},
		"unknown outcome":  {reply: writeReply{outcome: domain.WriteUnknown}, wantErr: public.ErrOutcomeUnknown},
		"daemon restarted": {reply: writeReply{err: service.ErrBootChanged}, wantErr: public.ErrWorkspaceRestarted},
		"offline":          {reply: writeReply{err: service.ErrNotConnected}, wantErr: public.ErrWorkspaceOffline},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, tenantID := newFixture(t), uuid.NewV7()
			w := f.createWorkspace(t, tenantID)
			ctx := tenantMember(t.Context(), tenantID)
			exec, err := f.svc.Launch(ctx, service.LaunchInput{
				TenantID: tenantID, WorkspaceID: w.ID, ExecutionID: domain.NewExecutionID(), Script: "cat",
			})
			if err != nil {
				t.Fatal(err)
			}
			f.daemon.writeReplies = []writeReply{tc.reply}
			err = f.svc.SendInput(ctx, spi.ProcessKey{WorkspaceID: w.ID, ExecutionID: exec.ID}, []byte("yes\n"), false)
			switch {
			case tc.wantCode != "":
				_ = apperrtest.RequireCode(t, err, tc.wantCode)
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("SendInput err = %v, want %v", err, tc.wantErr)
				}
			case err != nil:
				t.Fatalf("SendInput err = %v, want nil", err)
			}
			if len(f.daemon.writes) != 1 {
				t.Fatalf("attempts = %d, want 1", len(f.daemon.writes))
			}
			req := f.daemon.writes[0]
			if req.WriteID == uuid.Nil() || req.ExecutionID != exec.ID || req.BootSequence != f.daemon.bootSequence || string(req.Data) != "yes\n" {
				t.Fatalf("attempt = %+v", req)
			}
		})
	}
}

func TestWriteRejectsInvalidInputOtherInitiatorsAndOtherTenants(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewExecutionID()
	ctx := tenantMember(t.Context(), tenantID)
	if _, err := f.svc.Launch(ctx, service.LaunchInput{
		TenantID: tenantID, WorkspaceID: w.ID, ExecutionID: id, Script: "sh",
	}); err != nil {
		t.Fatal(err)
	}
	key := spi.ProcessKey{WorkspaceID: w.ID, ExecutionID: id}
	if err := f.svc.SendInput(ctx, key, nil, false); err != nil {
		t.Fatalf("empty input should be a no-op: %v", err)
	}
	if err := f.svc.SendInput(ctx, key, make([]byte, domain.MaxWriteBytes+1), false); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("oversized input err = %v, want ErrUnsupported", err)
	}
	err := f.svc.SendInput(tenantMember(t.Context(), tenantID), key, []byte("x"), false)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.GetExecutionRecord(t.Context(), service.GetExecutionRecordInput{
		TenantID: uuid.NewV7(), WorkspaceID: w.ID, ExecutionID: id,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(f.daemon.writes) != 0 {
		t.Fatalf("a refused write was sent: %+v", f.daemon.writes)
	}
}

// WriteStdin records the attempt and returns the next configured reply.
func (f *fakeDaemon) WriteStdin(_ context.Context, req service.WriteRequest) (domain.WriteOutcome, error) {
	f.writes = append(f.writes, req)
	if len(f.writeReplies) == 0 {
		return domain.WriteOK, nil
	}
	return f.writeReplies[len(f.writes)-1].outcome, f.writeReplies[len(f.writes)-1].err
}
