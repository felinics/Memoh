//go:build linux || darwin

package toolclient

import (
	"bytes"
	"context"
	"slices"
	"testing"

	connectrpc "connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

func TestSessionDirectoryFromTerminal(t *testing.T) {
	const (
		id       = "018f8d35-2e33-72ce-a8e9-1a1a8f217046"
		receipt  = `{"conversation_id":"` + id + `","archived":true}` + "\n"
		conflict = "Session has schedules; delete them before archiving.\n"
		unknown  = "Command outcome unknown.\n"
	)
	archive := []string{"session", "archive", "self"}
	unarchive := []string{"session", "unarchive", id}
	rename := []string{"session", "rename", id, "--name", "two words"}
	refuse := func(stderr string) *workspacev1.RunResponse {
		return &workspacev1.RunResponse{ExitCode: exitData, Stderr: []byte(stderr)}
	}
	var (
		sent  []string
		calls int
		reply *workspacev1.RunResponse
	)
	svc := &fakeToolService{handler: func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		sent = req.GetArgs()
		calls++
		if reply == nil {
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "private-input")
		}
		return reply, nil
	}}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x51)
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) { return grant, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Setenv(toolipc.SocketEnv, socket)
	for _, tc := range []struct {
		args, wire     []string
		reply          *workspacev1.RunResponse
		code           int
		stdout, stderr string
	}{
		{archive, archive, &workspacev1.RunResponse{Stdout: []byte(receipt)}, 0, receipt, ""},
		{[]string{"session", "rename", "--help"}, []string{"help", "session", "rename"}, &workspacev1.RunResponse{Stdout: []byte("usage\n")}, 0, "usage\n", ""},
		{archive, archive, refuse(conflict), 65, "", conflict},
		{archive, archive, refuse(conflict + "private-input"), 65, "", "memoh tool: invalid input\n"},
		{unarchive, unarchive, refuse(conflict), 65, "", "memoh tool: invalid input\n"},
		{archive, archive, nil, 69, "", unknown},
		{unarchive, unarchive, nil, 69, "", unknown},
		{rename, rename, nil, 69, "", unknown},
	} {
		reply = tc.reply
		var stdout, stderr bytes.Buffer
		code := RunRoot(t.Context(), tc.args, nil, &stdout, &stderr)
		if code != tc.code || stdout.String() != tc.stdout || stderr.String() != tc.stderr || !slices.Equal(sent, tc.wire) {
			t.Fatalf("%q sent %q: exit %d, stdout %q, stderr %q", tc.args, sent, code, stdout.String(), stderr.String())
		}
	}
	before := calls
	for _, args := range [][]string{{"session", "archive", ""}, {"session", "archive", "private-input"}, {"session", "rename", "self"}} {
		var stdout, stderr bytes.Buffer
		if code := RunRoot(t.Context(), args, nil, &stdout, &stderr); code != 64 || stdout.Len() != 0 || stderr.String() != usageMsg || calls != before {
			t.Fatalf("%q reached the server: exit %d, stderr %q", args, code, stderr.String())
		}
	}
}
