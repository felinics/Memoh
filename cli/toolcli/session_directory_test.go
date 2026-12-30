package toolcli_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestSessionDirectoryReceipts(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7().String()
	for _, tc := range []struct {
		args                []string
		path, target, label string
		receipt             string
	}{
		{[]string{"session", "rename", "self", "--name", "Notes"}, "session rename", "", "Notes", `{"conversation_id":"` + id + `","name":"Notes"}`},
		{[]string{"session", "rename", id, "--name", "Notes"}, "session rename", id, "Notes", `{"conversation_id":"` + id + `","name":"Notes"}`},
		{[]string{"session", "archive", "self"}, "session archive", "", "", `{"conversation_id":"` + id + `","archived":true}`},
		{[]string{"session", "unarchive", id}, "session unarchive", id, "", `{"conversation_id":"` + id + `","archived":false}`},
	} {
		calls := 0
		run := func(access agentcli.Access, data string, err error) toolcli.Result {
			return toolcli.RunManaged(t.Context(), agentCaller(), tc.args, nil, nil, access, func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
				calls++
				if req.Path != tc.path || req.Target != tc.target || req.Name != tc.label || req.MessageID != "" || req.Clock != nil || req.ScheduleID != "" {
					t.Fatalf("%q reached the operator as %+v", tc.args, req)
				}
				return []byte(data), err
			})
		}
		if got := run(agentcli.Access{ProvidersRead: true, ProvidersWrite: true}, tc.receipt, nil); got.ExitCode != 77 || calls != 0 {
			t.Fatalf("%q ran without session access", tc.args)
		}
		access := agentcli.Access{Session: true}
		if got := run(access, tc.receipt, nil); got.ExitCode != 0 || string(got.Stdout) != tc.receipt+"\n" || len(got.Stderr) != 0 {
			t.Fatalf("%q receipt: %+v", tc.args, got)
		}
		for _, lost := range []error{context.DeadlineExceeded, apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private")} {
			if got := run(access, "", lost); got.ExitCode != 69 || len(got.Stdout) != 0 || string(got.Stderr) != "Command outcome unknown.\n" {
				t.Fatalf("%q lost reply: %+v", tc.args, got)
			}
		}
		if got := run(access, "", nil); got.ExitCode != 69 || string(got.Stderr) != "Command outcome unknown.\n" {
			t.Fatalf("%q confirmed an empty receipt: %+v", tc.args, got)
		}
	}
}

func TestSessionDirectoryRefusals(t *testing.T) {
	t.Parallel()
	conflict := apperr.New(apperr.KindPrecondition, public.CodeScheduleArchiveConflict, "private")
	for _, tc := range []struct {
		args   []string
		err    error
		code   int
		stderr string
	}{
		{[]string{"session", "archive", "self"}, conflict, 65, "Session has schedules; delete them before archiving.\n"},
		{[]string{"schedule", "create", "--description=d", "--message=m", "--delay-seconds=60"}, conflict, 69, "Tool unavailable.\n"},
		{[]string{"session", "archive", "self"}, apperr.New(apperr.KindPrecondition, "other", "private"), 69, "Tool unavailable.\n"},
		{[]string{"session", "archive", uuid.NewV7().String()}, apperr.New(apperr.KindPermissionDenied, "forbidden", "private"), 77, "Tool access denied.\n"},
		{[]string{"session", "unarchive", "self"}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "private"), 77, "Tool access denied.\n"},
		{[]string{"session", "rename", "self", "--name=private"}, apperr.New(apperr.KindInvalidInput, public.CodeInvalidInput, "private"), 64, "Usage: memoh tool --help\n"},
	} {
		got := toolcli.RunManaged(t.Context(), agentCaller(), tc.args, nil, nil, agentcli.Access{Session: true}, func(context.Context, op.ManagedRequest) ([]byte, error) {
			return nil, tc.err
		})
		if got.ExitCode != tc.code || len(got.Stdout) != 0 || string(got.Stderr) != tc.stderr {
			t.Fatalf("%q: %d %q", tc.args, got.ExitCode, got.Stderr)
		}
	}
}
