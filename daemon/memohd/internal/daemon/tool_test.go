//go:build linux || darwin

package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/cryptotest"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/execution"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

type fakeToolHandler struct {
	mu      sync.Mutex
	calls   int
	auths   []string
	reqs    []*workspacev1.RunRequest
	handler func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error)
}

func (f *fakeToolHandler) Run(ctx context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
	return f.handler(ctx, req)
}

func startToolHTTPServer(t *testing.T, svc *fakeToolHandler) *httptest.Server {
	t.Helper()
	cs := connectrpc.NewServer()
	workspacev1connect.RegisterToolServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.mu.Lock()
		svc.calls++
		svc.auths = append(svc.auths, r.Header.Get("Authorization"))
		svc.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	t.Cleanup(srv.Close)
	return srv
}

func startToolDaemon(t *testing.T, serverURL string) (*upstreamtest.Server, *upstreamtest.Conn, func() string) {
	t.Helper()
	sockets := make(chan string, 4)
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{
		serverURL: serverURL,
		start: func(ctx context.Context, spec proc.Spec) (execution.Process, error) {
			for _, entry := range spec.Overrides {
				if socket, ok := strings.CutPrefix(entry, toolipc.SocketEnv+"="); ok {
					sockets <- socket
				}
			}
			return execution.StartProcess(ctx, spec)
		},
	})
	return srv, srv.WaitConn(t, 0, settleTimeout), func() string {
		t.Helper()
		select {
		case socket := <-sockets:
			return socket
		default:
			t.Fatal("spawn did not receive a private socket")
			return ""
		}
	}
}

func requireToolRemoved(t *testing.T, socket string) {
	t.Helper()
	if !proctest.Eventually(settleTimeout, func() bool {
		_, err := os.Stat(filepath.Dir(socket))
		return errors.Is(err, os.ErrNotExist)
	}) {
		t.Fatal("execution left its tool socket directory behind")
	}
}

func legacyClientDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "memoh")
	writeFile(t, path, "#!/bin/sh\n: > \"$0.ran\"\nexit 86\n", 0o700)
	t.Cleanup(func() {
		if _, err := os.Stat(path + ".ran"); !errors.Is(err, os.ErrNotExist) {
			t.Error("the legacy personal client ran in a managed terminal")
		}
	})
	return dir
}

func TestWorkspaceToolQueuedLaunchCannotCrossLinks(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	resume := make(chan struct{})
	dial := dialFunc(func(ctx context.Context, instanceID string) (upstream.Conn, error) {
		conn, err := srv.Dial(ctx, instanceID)
		if err != nil {
			return nil, err
		}
		return pausedReplyConn{Conn: conn, resume: resume}, nil
	})
	var starts atomic.Int32
	startDaemon(t, srv, t.TempDir(), daemonOptions{
		dialer:    dial,
		serverURL: "https://api.memoh.example",
		start: func(context.Context, proc.Spec) (execution.Process, error) {
			starts.Add(1)
			return nil, errors.New("unexpected launch")
		},
	})
	conn := srv.WaitConn(t, 0, settleTimeout)
	hold := upstream.Command{ID: "hold-queue", Kind: upstream.CommandReadOutput, StartSeq: firstSeq, ExecutionID: "exec_queued"}
	conn.Send(hold)
	cmd := spawnCmd("exec_queued", `exit 0`)
	cmd.Spawn.ToolCredential = bytes.Repeat([]byte{1}, upstream.ToolCredentialSize)
	conn.Send(cmd)
	barrier := upstream.Command{Kind: upstream.CommandReadOutput, StartSeq: firstSeq, ExecutionID: "exec_barrier"}
	requireStatus(t, conn.Call(t, barrier, settleTimeout), upstream.ReplyNotFound)
	conn.Drop()
	close(resume)
	next := srv.WaitConn(t, 1, settleTimeout)
	if starts.Load() != 0 || len(next.Hello().Live) != 0 {
		t.Fatal("a queued start escaped the closed link")
	}
}

func TestManagedLoginIsolationWithoutToolSocket(t *testing.T) {
	for _, key := range []string{"MEMOHD_TOKEN", toolipc.SocketEnv, toolipc.ExecutionIDEnv, "MEMOH_TOKEN", "memoh_token", "MEMOH_SERVER", "MEMOH_TEAM", "MEMOH_TENANT", "MEMOH_PROFILE", "MEMOH_CONFIG", "MEMOH_NO_PROFILE", "memoh_no_profile"} {
		t.Setenv(key, "private")
	}
	inherited, custom, bin := t.TempDir(), t.TempDir(), legacyClientDir(t)
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", inherited)
	t.Setenv("MEMOH_OUTPUT", "json")
	srv, conn, _ := startToolDaemon(t, "https://api.memoh.example")
	const script = `
		test -z "${MEMOHD_TOKEN+x}${MEMOHD_TOOL_SOCKET+x}${MEMOHD_EXECUTION_ID+x}${MEMOH_TOKEN+x}${memoh_token+x}${MEMOH_SERVER+x}${MEMOH_TEAM+x}${MEMOH_TENANT+x}${MEMOH_PROFILE+x}${MEMOH_CONFIG+x}${memoh_no_profile+x}" || exit 1
		test "$MEMOH_NO_PROFILE" = 1 && test "$XDG_CONFIG_HOME" = "$WANT_CONFIG_HOME" || exit 2
		test "$MEMOH_OUTPUT" = json && test "$MEMOH_NO_INPUT" = 1 && test "${PATH#*:}" = "$WANT_PATH" || exit 3
		test "$(command -v memoh)" = "${PATH%%:*}/memoh" && test "${PATH%%:*}" != "$WANT_PATH" || exit 4
		err=$(memoh tool list 2>&1)
		test $? = 69 && test "$err" = 'memoh tool is unavailable'`
	t.Run("no credential", func(t *testing.T) {
		cmd := spawnCmd("exec_no_credential", script)
		cmd.Spawn.Env = []string{"WANT_PATH=" + bin, "MEMOH_NO_INPUT=1", "WANT_CONFIG_HOME=" + inherited}
		requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
		requireResult(t, srv.WaitEvent(t, cmd.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	})
	t.Run("IPC creation fails", func(t *testing.T) {
		override := legacyClientDir(t)
		cmd := spawnCmd("exec_ipc_failure", script)
		cmd.Spawn.Env = []string{"PATH=" + override, "WANT_PATH=" + override, "MEMOH_NO_INPUT=1", "XDG_CONFIG_HOME=" + custom, "WANT_CONFIG_HOME=" + custom}
		cmd.Spawn.ToolCredential = bytes.Repeat([]byte{1}, upstream.ToolCredentialSize)
		// Reserve the socket directory the terminal will try to create.
		seed := uint64(os.Getpid())
		cryptotest.SetGlobalRandom(t, seed)
		_, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
			return toolipc.Grant{}, toolipc.ErrUnavailable
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		cryptotest.SetGlobalRandom(t, seed)
		requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
		requireResult(t, srv.WaitEvent(t, cmd.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	})
}

func TestWorkspaceToolLoopbackEndToEndAndPeerIsolation(t *testing.T) {
	t.Setenv("PATH", legacyClientDir(t))
	t.Setenv(toolipc.SocketEnv, "inherited")
	t.Setenv("MEMOHD_TOKEN", "private")
	t.Setenv("MEMOH_TOKEN", "private")
	t.Setenv("MEMOH_CONFIG", "private")
	t.Setenv("MEMOH_SERVER", "https://owner.invalid")
	t.Setenv("MEMOH_NO_PROFILE", "0")

	svc := &fakeToolHandler{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		svc.reqs = append(svc.reqs, req)
		svc.mu.Unlock()
		switch {
		case slices.Equal(req.GetArgs(), []string{"list"}):
			return &workspacev1.RunResponse{Stdout: []byte("help\nlist\n")}, nil
		case slices.Equal(req.GetArgs(), []string{"help", "--stdin"}) && string(req.GetStdin()) == "list\n":
			return &workspacev1.RunResponse{Stdout: []byte("memoh tool list\n")}, nil
		case slices.Equal(req.GetArgs(), []string{"session", "list"}):
			return nil, connectrpc.NewError(connectrpc.CodePermissionDenied, "private")
		case slices.Equal(req.GetArgs(), []string{"help", "list"}):
			return &workspacev1.RunResponse{Stderr: []byte("private diagnostic\n"), ExitCode: 64}, nil
		default:
			t.Error("unexpected managed command reached ToolService")
			return nil, errors.New("unexpected tool request")
		}
	}
	httpSrv := startToolHTTPServer(t, svc)
	srv, conn, socket := startToolDaemon(t, httpSrv.URL)

	cred := bytes.Repeat([]byte{0x44}, upstream.ToolCredentialSize)
	wantCred, _ := toolipc.EncodeCredential(cred)
	dir := legacyClientDir(t)
	owner := spawnCmd("exec_owner", `
		test -z "${MEMOHD_TOKEN+x}" && test -S "$MEMOHD_TOOL_SOCKET" || exit 1
		test "$MEMOHD_EXECUTION_ID" = "exec_owner" || exit 2
		test "$(command -v memoh)" = "${MEMOHD_TOOL_SOCKET%/*}/memoh" || exit 3
		test "${PATH#*:}" = "$WANT_PATH" || exit 14
		case "$(/usr/bin/env)" in *"`+wantCred+`"* ) exit 4;; esac
		test -z "${MEMOH_TOKEN+x}${MEMOH_CONFIG+x}" && test "$MEMOH_NO_PROFILE" = 1 || exit 8
		test "$MEMOH_SERVER" = http://127.0.0.1:18080 || exit 9
		read -r line || exit 10
		err=$(memoh session list 2>&1)
		test $? = 77 && test "$err" = 'Tool access denied.' || exit 11
		err=$(unset MEMOHD_TOOL_SOCKET; memoh session list 2>&1)
		test $? = 69 && test "$err" = 'memoh tool is unavailable' || exit 12
		err=$(memoh --server https://example.invalid session list 2>&1)
		test $? = 64 && test "$err" = 'Usage: memoh tool <command>' || exit 15
		err=$(memoh tool unknown 2>&1)
		test $? = 64 && test "$err" = 'Usage: memoh tool <command>' || exit 13
		out=$(memoh tool list) && test "$out" = "$(printf 'help\nlist')" || exit 5
		out=$(printf 'list\n' | memoh tool help --stdin) && test "$out" = 'memoh tool list' || exit 6
		err=$(memoh tool help list 2>&1)
		test $? = 64 && test "$err" = 'Usage: memoh tool <command>' || exit 7
	`)
	owner.Spawn.Env = []string{"PATH=" + dir, "WANT_PATH=" + dir, "MEMOH_SERVER=http://127.0.0.1:18080"}
	owner.Spawn.ToolCredential = cred
	invalid := owner
	invalid.Spawn.Env = []string{"memoh_NO_PROFILE=0"}
	requireStatus(t, conn.Call(t, invalid, settleTimeout), upstream.ReplyError)
	requireStatus(t, conn.Call(t, owner, settleTimeout), upstream.ReplyOK)
	path := socket()

	// Another execution attempting to reuse the socket path must be denied.
	other := spawnCmd("exec_other", `
		test -z "${MEMOHD_TOOL_SOCKET+x}${MEMOHD_EXECUTION_ID+x}${MEMOHD_TOKEN+x}" || exit 1
		test "$MEMOH_NO_PROFILE" = 1 && test -z "${MEMOH_TOKEN+x}${MEMOH_CONFIG+x}${MEMOH_SERVER+x}" || exit 3
		err=$(MEMOHD_TOOL_SOCKET='`+path+`' '`+filepath.Dir(path)+`/memoh' tool list 2>&1)
		test $? = 77 && test "$err" = 'Tool access denied.' || exit 2
	`)
	other.Spawn.Env = []string{"PATH=" + t.TempDir()}
	requireStatus(t, conn.Call(t, other, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, other.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 0})
	// Keep the owner and its grant live until the other peer has been denied.
	write := upstream.Command{
		Kind: upstream.CommandWriteStdin, ExecutionID: owner.ExecutionID, StartSeq: firstSeq,
		Write: upstream.WriteRequest{ID: uuid.NewV7(), Data: []byte("continue\n")},
	}
	requireStatus(t, conn.Call(t, write, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, owner.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 0})
	requireToolRemoved(t, path)

	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.calls != 4 || len(svc.reqs) != 4 {
		t.Fatalf("expected 4 tool calls from owner only, got %d", svc.calls)
	}
	for i := range 4 {
		if svc.auths[i] != "Bearer "+wantCred {
			t.Fatalf("call %d did not use the terminal credential", i)
		}
		if svc.reqs[i].GetExecutionId() != "exec_owner" ||
			svc.reqs[i].GetWorkspaceId() != upstreamtest.DefaultIdentity.WorkspaceID ||
			svc.reqs[i].GetTenantId() != upstreamtest.DefaultIdentity.TenantID {
			t.Fatalf("call %d scope mismatch: %+v", i, svc.reqs[i])
		}
	}
}

func TestWorkspaceToolCallFailureLeavesOtherCallsRunning(t *testing.T) {
	t.Setenv("PATH", legacyClientDir(t))
	pending, resume := make(chan struct{}), make(chan struct{})
	svc := &fakeToolHandler{}
	svc.handler = func(ctx context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		switch strings.Join(req.GetArgs(), " ") {
		case "help ask":
			close(pending)
			select {
			case <-resume:
				return &workspacev1.RunResponse{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "help list":
			select {
			case <-pending:
				return nil, connectrpc.NewError(connectrpc.CodeResourceExhausted, "private")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "help " + "help":
			return nil, connectrpc.NewError(connectrpc.CodeDeadlineExceeded, "private")
		case "list":
			close(resume)
			return &workspacev1.RunResponse{}, nil
		default:
			t.Error("unexpected tool request")
			return nil, errors.New("unexpected tool request")
		}
	}
	srv, conn, socket := startToolDaemon(t, startToolHTTPServer(t, svc).URL)
	cmd := spawnCmd("exec_busy", `
		test "$(command -v memoh)" = "${MEMOHD_TOOL_SOCKET%/*}/memoh" || exit 2
		memoh ask --help &
		pid=$!
		for target in list help; do
			err=$(memoh tool help "$target" 2>&1)
			test $? = 69 && test "$err" = 'memoh tool is unavailable' || exit 1
		done
		memoh tool list && wait "$pid"
	`)
	cmd.Spawn.ToolCredential = bytes.Repeat([]byte{2}, upstream.ToolCredentialSize)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, cmd.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.calls != 4 {
		t.Fatalf("expected one request per invocation, got %d", svc.calls)
	}
	requireToolRemoved(t, socket())
}
