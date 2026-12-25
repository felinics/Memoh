package integration_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

// writeReply is what the daemon port returns for one attempt.
type writeReply struct {
	outcome domain.WriteOutcome
	err     error
}

func TestWriteReportsWhetherTheInputWasApplied(t *testing.T) {
	t.Parallel()
	unanswered := writeReply{outcome: domain.WriteUnknown}
	offline := writeReply{err: service.ErrNotConnected}
	for name, tc := range map[string]struct {
		replies      []writeReply
		want         domain.WriteOutcome
		wantCode     string
		wantAttempts int
	}{
		"applied":                            {replies: []writeReply{{outcome: domain.WriteOK}}, want: domain.WriteOK, wantAttempts: 1},
		"process has ended":                  {replies: []writeReply{{outcome: domain.WriteFailed}}, want: domain.WriteFailed, wantAttempts: 1},
		"reply lost, then confirmed":         {replies: []writeReply{unanswered, {outcome: domain.WriteOK}}, want: domain.WriteOK, wantAttempts: 2},
		"reply lost, then offline":           {replies: []writeReply{unanswered, offline, offline}, want: domain.WriteUnknown, wantAttempts: 3},
		"never answered":                     {replies: []writeReply{unanswered, unanswered, unanswered}, want: domain.WriteUnknown, wantAttempts: 3},
		"daemon restarted":                   {replies: []writeReply{{err: service.ErrBootChanged}}, want: domain.WriteUnknown, wantAttempts: 1},
		"reply lost, then daemon restarted":  {replies: []writeReply{unanswered, {err: service.ErrBootChanged}}, want: domain.WriteUnknown, wantAttempts: 2},
		"never sent":                         {replies: []writeReply{offline, offline, offline}, wantCode: public.CodeDaemonFailed, wantAttempts: 3},
		"never sent, then the process ended": {replies: []writeReply{offline, {outcome: domain.WriteFailed}}, want: domain.WriteFailed, wantAttempts: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, tenantID := newFixture(t), uuid.NewV7()
			w := f.createWorkspace(t, tenantID)
			id := domain.NewTerminalID()
			f.daemon.pty = true
			record, launchErr := f.svc.Launch(teamManager(t.Context(), tenantID), service.LaunchInput{TenantID: tenantID, WorkspaceID: w.ID, TerminalID: id, Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80}})
			if launchErr != nil {
				t.Fatal(launchErr)
			}
			f.daemon.writeReplies = tc.replies
			writeID := uuid.NewV7()
			got, err := f.svc.SendPTYInput(t.Context(), record, writeID, []byte("yes\n"))
			if tc.wantCode != "" {
				_ = apperrtest.RequireCode(t, err, tc.wantCode)
			} else if err != nil || got != tc.want {
				t.Fatalf("WriteStdin = (%q, %v), want %q", got, err, tc.want)
			}
			if len(f.daemon.writes) != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d", len(f.daemon.writes), tc.wantAttempts)
			}
			for _, req := range f.daemon.writes {
				if req.WriteID != writeID || req.BootSequence != f.daemon.bootSequence || string(req.Data) != "yes\n" {
					t.Fatalf("attempt = %+v, want the same write ID and the bound boot", req)
				}
			}
		})
	}
}

func TestWriteRejectsInvalidInputAndOtherTenants(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewTerminalID()
	f.daemon.pty = true
	record, launchErr := f.svc.Launch(teamManager(t.Context(), tenantID), service.LaunchInput{TenantID: tenantID, WorkspaceID: w.ID, TerminalID: id, Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80}})
	if launchErr != nil {
		t.Fatal(launchErr)
	}
	for name, input := range map[string]struct {
		id   uuid.UUID
		data []byte
	}{
		"no write ID": {uuid.Nil(), []byte("x")}, "no data": {uuid.NewV7(), nil}, "too long": {uuid.NewV7(), make([]byte, domain.MaxWriteBytes+1)},
	} {
		_, err := f.svc.SendPTYInput(t.Context(), record, input.id, input.data)
		if err == nil {
			t.Fatal("accepted " + name)
		}
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	}
	_, err := f.svc.GetTerminal(t.Context(), service.GetTerminalInput{TenantID: uuid.NewV7(), TerminalID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(f.daemon.writes) != 0 {
		t.Fatal("a refused write was sent")
	}
}

// WriteStdin records the attempt and returns the next configured reply.
func (f *fakeDaemon) WriteStdin(_ context.Context, req service.WriteRequest) (domain.WriteOutcome, error) {
	f.writes = append(f.writes, req)
	reply := f.writeReplies[len(f.writes)-1]
	return reply.outcome, reply.err
}
