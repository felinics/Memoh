//go:build linux || darwin

package toolclient

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

func TestSpawnPinsMessageIDInWireArgsAndReportsSafeUnknownID(t *testing.T) {
	t.Parallel()
	const (
		explicitID = "01234567-89ab-7def-8123-456789abcdef"
		targetID   = "01234567-89ab-7def-8123-456789abcde0"
		provider   = "llmp_01jqq5keq0f00b72qj1z9ar44e"
		secretTask = "super-secret-opening-task"
	)

	// 1. Omitted --message-id appends a generated UUIDv7 onto wire args.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"agent spawn", []string{"agent", "spawn", "--name", "auditor", "--message", secretTask}},
		{"agent spawn root bool flag", []string{"agent", "spawn", "--root", "--message", secretTask}},
		{"agent spawn message literal flag", []string{"agent", "spawn", "--name", "auditor", "-m", "--message-id"}},
		{"session spawn", []string{"session", "spawn", "--agent", targetID, "--provider", provider, "--message", secretTask}},
	} {
		call, err := parseInvocation(t.Context(), tc.args)
		if err != nil {
			t.Fatalf("%s: parseInvocation failed: %v", tc.name, err)
		}
		if _, parseErr := uuid.Parse(call.messageID); parseErr != nil {
			t.Fatalf("%s: invalid pinned messageID %q: %v", tc.name, call.messageID, parseErr)
		}
		wantTail := []string{"--message-id", call.messageID}
		if len(call.args) < 2 || !slices.Equal(call.args[len(call.args)-2:], wantTail) {
			t.Fatalf("%s: wire args %v do not end with %v", tc.name, call.args, wantTail)
		}
	}

	// 2. Explicit --message-id is preserved verbatim without duplication.
	for _, args := range [][]string{
		{"agent", "spawn", "--name", "auditor", "--message-id", explicitID, "--message", secretTask},
		{"agent", "spawn", "--name", "auditor", "--message-id=" + explicitID, "--message", secretTask},
		{"session", "spawn", "--agent", targetID, "--provider", provider, "--message-id", explicitID, "--message", secretTask},
	} {
		call, err := parseInvocation(t.Context(), args)
		if err != nil {
			t.Fatalf("explicit parseInvocation(%v): %v", args, err)
		}
		if call.messageID != explicitID || !slices.Equal(call.args, args) {
			t.Fatalf("explicit message-id mutated: id=%q got=%v want=%v", call.messageID, call.args, args)
		}
	}

	// 3. Unknown outcomes never retry, never leak task text, and include the pinned message_id.
	var calls atomic.Int32
	var gotArgs []string
	svc := &fakeToolService{handler: func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		calls.Add(1)
		gotArgs = slices.Clone(req.GetArgs())
		if calls.Load() == 1 {
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, secretTask)
		}
		return &workspacev1.RunResponse{ExitCode: 69, Stderr: []byte(toolipc.CommandOutcomeUnknown)}, nil
	}}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x41)
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) { return grant, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	for attempt := 1; attempt <= 2; attempt++ {
		var stdout, stderr bytes.Buffer
		args := []string{"agent", "spawn", "--name", "auditor", "--message", secretTask}
		code := run(t.Context(), args, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: socket}))
		if code != 69 || stdout.Len() != 0 || int(calls.Load()) != attempt {
			t.Fatalf("attempt %d: code=%d stdout=%q calls=%d", attempt, code, stdout.String(), calls.Load())
		}
		if len(gotArgs) < 2 || gotArgs[len(gotArgs)-2] != "--message-id" {
			t.Fatalf("attempt %d: missing wire --message-id in %v", attempt, gotArgs)
		}
		pinnedID := gotArgs[len(gotArgs)-1]
		wantErr := "Command outcome unknown (message_id=" + pinnedID + ").\n"
		if stderr.String() != wantErr || strings.Contains(stderr.String(), secretTask) {
			t.Fatalf("attempt %d: stderr=%q, want %q", attempt, stderr.String(), wantErr)
		}
	}
}
