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

func TestWorkspaceToolLoopbackEndToEndAndPeerIsolation(t *testing.T) {
	t.Setenv(toolipc.SocketEnv, "inherited")
	t.Setenv("MEMOHD_TOKEN", "private")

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
		default:
			return &workspacev1.RunResponse{Stderr: []byte("usage\n"), ExitCode: 64}, nil
		}
	}
	httpSrv := startToolHTTPServer(t, svc)
	srv, conn, socket := startToolDaemon(t, httpSrv.URL)

	cred := bytes.Repeat([]byte{0x44}, upstream.ToolCredentialSize)
	wantCred, _ := toolipc.EncodeCredential(cred)
	dir := t.TempDir()
	owner := spawnCmd("exec_owner", `
		test -z "${MEMOHD_TOKEN+x}" && test -S "$MEMOHD_TOOL_SOCKET" || exit 1
		test "$MEMOHD_EXECUTION_ID" = "exec_owner" || exit 2
		test "$(command -v memoh)" = "${MEMOHD_TOOL_SOCKET%/*}/memoh" || exit 3
		case "$(env)" in *"`+wantCred+`"* ) exit 4;; esac
		out=$(memoh tool list) && test "$out" = "$(printf 'help\nlist')" || exit 5
		out=$(printf 'list\n' | memoh tool help --stdin) && test "$out" = 'memoh tool list' || exit 6
		err=$(memoh tool unknown 2>&1)
		test $? = 64 && test "$err" = 'usage' || exit 7
	`)
	owner.Spawn.Env = []string{"PATH=" + dir}
	owner.Spawn.ToolCredential = cred
	requireStatus(t, conn.Call(t, owner, settleTimeout), upstream.ReplyOK)
	path := socket()

	// Another execution attempting to reuse the socket path must be denied.
	other := spawnCmd("exec_other", `
		test -z "${MEMOHD_TOOL_SOCKET+x}${MEMOHD_EXECUTION_ID+x}${MEMOHD_TOKEN+x}" || exit 1
		err=$(MEMOHD_TOOL_SOCKET='`+path+`' '`+filepath.Dir(path)+`/memoh' tool list 2>&1)
		test $? = 77 && test "$err" = 'Tool access denied.' || exit 2
	`)
	other.Spawn.Env = []string{"PATH=" + t.TempDir()}
	requireStatus(t, conn.Call(t, other, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, other.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 0})
	requireResult(t, srv.WaitEvent(t, owner.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 0})
	requireToolRemoved(t, path)

	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.calls != 3 || len(svc.reqs) != 3 {
		t.Fatalf("expected 3 tool calls from owner only, got %d", svc.calls)
	}
	for i := range 3 {
		if svc.auths[i] != "Bearer "+wantCred {
			t.Fatalf("call %d auth = %q, want Bearer %s", i, svc.auths[i], wantCred)
		}
		if svc.reqs[i].GetExecutionId() != "exec_owner" ||
			svc.reqs[i].GetWorkspaceId() != upstreamtest.DefaultIdentity.WorkspaceID ||
			svc.reqs[i].GetTenantId() != upstreamtest.DefaultIdentity.TenantID {
			t.Fatalf("call %d scope mismatch: %+v", i, svc.reqs[i])
		}
	}
}
