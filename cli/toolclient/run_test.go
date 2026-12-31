//go:build linux || darwin

package toolclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

type fakeToolService struct {
	mu      sync.Mutex
	calls   int
	auths   []string
	paths   []string
	reqs    []*workspacev1.RunRequest
	handler func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error)
}

func (f *fakeToolService) Run(ctx context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
	return f.handler(ctx, req)
}

func startLoopbackToolServer(t *testing.T, svc *fakeToolService) *httptest.Server {
	t.Helper()
	cs := connectrpc.NewServer()
	workspacev1connect.RegisterToolServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Equal(r.Header.Values("X-Memoh-Ask-Cli"), []string{"1"}) {
			t.Error("expected exactly one Ask CLI capability header with value 1")
		}
		if !slices.Equal(r.Header.Values("X-Memoh-Agent-Cli"), []string{"1"}) {
			t.Error("expected exactly one Agent CLI capability header with value 1")
		}
		svc.mu.Lock()
		svc.calls++
		svc.auths = append(svc.auths, r.Header.Get("Authorization"))
		svc.paths = append(svc.paths, r.URL.Path)
		svc.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	t.Cleanup(srv.Close)
	return srv
}

func testGrant(baseURL string, credByte byte) toolipc.Grant {
	cred, ok := toolipc.EncodeCredential(bytes.Repeat([]byte{credByte}, toolipc.CredentialSize))
	if !ok {
		panic("bad test credential")
	}
	return toolipc.Grant{
		BaseURL:     baseURL,
		Credential:  cred,
		ExecutionID: "exec_01tool",
		WorkspaceID: "wrk_01tool",
		TenantID:    "tnt_01tool",
	}
}

func envMap(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestRunRootPreservesManagedWireArguments(t *testing.T) {
	const (
		receipt  = "{\"accepted\":true}\n"
		provider = "llmp_01jqq5keq0f00b72qj1z9ar44e"
		negative = `{"provider_id":"` + provider + `","ok":false}` + "\n"
	)
	probe := []string{"provider", "test", "--provider", provider}
	svc := &fakeToolService{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		svc.reqs = append(svc.reqs, req)
		if slices.Equal(req.GetArgs(), probe) {
			return &workspacev1.RunResponse{Stdout: []byte(negative), ExitCode: 1}, nil
		}
		return &workspacev1.RunResponse{Stdout: []byte(receipt)}, nil
	}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x35)
	var fetches atomic.Int32
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
		fetches.Add(1)
		return grant, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Setenv(toolipc.SocketEnv, socket)
	t.Setenv("MEMOH_TOKEN", "unused")
	t.Setenv("MEMOH_CONFIG", "unused")
	t.Setenv("MEMOH_SERVER", "http://127.0.0.1:1")
	const (
		id   = "01234567-89ab-7def-8123-456789abcdef"
		form = `{"questions":[{"id":"q1","question":"Keep --stdin verbatim?"}]}`
	)
	for i, tc := range []struct {
		args, want []string
		input      string
	}{
		{[]string{"tool", "list"}, []string{"list"}, ""},
		{[]string{"tool", "list", "--json"}, []string{"list", "--json"}, ""},
		{[]string{"tool", "list", "--help"}, []string{"help", "list"}, ""},
		{[]string{"tool", "help"}, []string{"help"}, ""},
		{[]string{"tool", "help", "--help"}, []string{"help", "help"}, ""},
		{[]string{"tool", "help", "ask"}, []string{"help", "ask"}, ""},
		{[]string{"tool", "help", "ask", "create"}, []string{"help", "ask", "create"}, ""},
		{[]string{"tool", "help", "github"}, []string{"help", "github"}, ""},
		{[]string{"session", "new", "--message-id", id, "-m", "first"}, []string{"session", "new", "--message-id", id, "-m", "first"}, ""},
		{[]string{"session", "note", "--message", "made progress"}, []string{"session", "note", "--message", "made progress"}, ""},
		{[]string{"session", "fail", "-m", "blocked"}, []string{"session", "fail", "-m", "blocked"}, ""},
		{[]string{"session", "stop", "self"}, []string{"session", "stop", "self"}, ""},
		{[]string{"tool", "help", "--stdin"}, []string{"help", "--stdin"}, "ask\n"},
		{[]string{"--help"}, []string{"--help"}, ""},
		{[]string{"-h"}, []string{"--help"}, ""},
		{[]string{"tool", "--help"}, []string{"--help"}, ""},
		{[]string{"ask", "--help"}, []string{"help", "ask"}, ""},
		{[]string{"ask", "-h"}, []string{"help", "ask"}, ""},
		{[]string{"ask", "create", "--help"}, []string{"help", "ask", "create"}, ""},
		{[]string{"ask", "wait", "--help"}, []string{"help", "ask", "wait"}, ""},
		{[]string{"ask", "get", "-h"}, []string{"help", "ask", "get"}, ""},
		{[]string{"ask", "list", "--help"}, []string{"help", "ask", "list"}, ""},
		{[]string{"ask", "answer", "--help"}, []string{"help", "ask", "answer"}, ""},
		{[]string{"ask", "create", "--message-id", id, "--json", form}, []string{"ask", "create", "--message-id", id, "--json", form}, ""},
		{[]string{"ask", "get", "123"}, []string{"ask", "get", "123"}, ""},
		{[]string{"ask", "list", "--after", "27"}, []string{"ask", "list", "--after", "27"}, ""},
		{[]string{"agent", "config", "--help"}, []string{"help", "agent", "config"}, ""},
		{[]string{"agent", "sql", "--help"}, []string{"help", "agent", "sql"}, ""},
		{[]string{"session", "sql", "--help"}, []string{"help", "session", "sql"}, ""},
		{[]string{"agent", "sql", "--schema"}, []string{"agent", "sql", "--schema"}, ""},
		{[]string{"provider", "-h"}, []string{"help", "provider"}, ""},
		{[]string{"session", "list"}, []string{"session", "list"}, ""},
		{[]string{"session", "list", "--parent", "self"}, []string{"session", "list", "--parent", "self"}, ""},
		{[]string{"session", "history", id, "--last", "5"}, []string{"session", "history", id, "--last", "5"}, ""},
		{[]string{"session", "status", "self"}, []string{"session", "status", "self"}, ""},
		{[]string{"session", "config", "get", "-h"}, []string{"help", "session", "config", "get"}, ""},
		{[]string{"agent", "submit", "--message-id", id, "--message", "two words"}, []string{"agent", "submit", "--message-id", id, "--message", "two words"}, ""},
		{[]string{"schedule", "list", "--after", "opaque"}, []string{"schedule", "list", "--after", "opaque"}, ""},
		{probe, probe, ""},
	} {
		var stdout, stderr bytes.Buffer
		stdin := strings.NewReader("shell input")
		if tc.input != "" {
			stdin = strings.NewReader(tc.input)
		}
		code := RunRoot(t.Context(), tc.args, stdin, &stdout, &stderr)
		wantCode, wantReceipt := 0, receipt
		if slices.Equal(tc.args, probe) {
			wantCode, wantReceipt = 1, negative
		}
		if code != wantCode || stdout.String() != wantReceipt || stderr.Len() != 0 || int(fetches.Load()) != i+1 {
			t.Fatalf("managed root failed to deliver %q: exit %d", tc.want[0], code)
		}
		if tc.input == "" && stdin.Len() != len("shell input") {
			t.Fatal("managed command consumed shell input")
		}
		svc.mu.Lock()
		ok := svc.calls == i+1 && len(svc.reqs) == i+1 && svc.auths[i] == "Bearer "+grant.Credential &&
			svc.paths[i] == workspacev1connect.ToolServiceRunProcedure && slices.Equal(svc.reqs[i].GetArgs(), tc.want) &&
			string(svc.reqs[i].GetStdin()) == tc.input && svc.reqs[i].GetExecutionId() == grant.ExecutionID &&
			svc.reqs[i].GetWorkspaceId() == grant.WorkspaceID && svc.reqs[i].GetTenantId() == grant.TenantID
		svc.mu.Unlock()
		if !ok {
			t.Fatal("managed routing changed the grant, arguments or input")
		}
	}
	before := fetches.Load()
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"tool", "ask", "list"}, 64},
		{[]string{"agent", "status", "--token=private-input"}, 64},
		{[]string{"tool", "help", "--token=private-input"}, 64},
		{[]string{"tool", "help", "auth"}, 64},
		{[]string{"tool", "help", "script"}, 64},
		{[]string{"tool", "help", "bad/private-input"}, 64},
		{[]string{"auth", "--help"}, 64},
		{[]string{"script", "--help"}, 64},
		{[]string{"agent", "commit", "--message-id", id, "--file", "private-input"}, 65},
	} {
		var stderr bytes.Buffer
		if code := RunRoot(t.Context(), tc.args, nil, io.Discard, &stderr); code != tc.code || fetches.Load() != before || strings.Contains(stderr.String(), "private-input") {
			t.Fatal("invalid arguments reached the credential socket or leaked to stderr")
		}
	}
}

func TestAskCreateNeverReplaysOrAcceptsAnEmptyReceipt(t *testing.T) {
	svc := &fakeToolService{}
	var calls atomic.Int32
	svc.handler = func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		switch calls.Add(1) {
		case 1:
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "private-input")
		case 2:
			return &workspacev1.RunResponse{}, nil
		default:
			return nil, connectrpc.NewError(connectrpc.CodePermissionDenied, "private-input")
		}
	}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x49)
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
		return grant, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Setenv(toolipc.SocketEnv, socket)
	args := []string{"ask", "create", "--message-id", "01234567-89ab-7def-8123-456789abcdef", "--json", `{"questions":[{"id":"q","question":"private-input"}]}`}
	for i, want := range []string{"Ask outcome unknown.\n", "Ask outcome unknown.\n", deniedMsg} {
		var stdout, stderr bytes.Buffer
		wantCode := exitUnavailable
		if want == deniedMsg {
			wantCode = exitNoPerm
		}
		code := RunRoot(t.Context(), args, nil, &stdout, &stderr)
		if code != wantCode || stdout.Len() != 0 || stderr.String() != want || int(calls.Load()) != i+1 {
			t.Fatal("an unconfirmed creation was retried, disclosed or reported successful")
		}
	}
}

func TestManagedOutcomeNeedsAnExactMarkerOrLostReply(t *testing.T) {
	t.Parallel()
	const (
		id      = "01234567-89ab-7def-8123-456789abcdef"
		unknown = "Command outcome unknown.\n"
		ask     = "Ask outcome unknown.\n"
	)
	write := []string{"agent", "submit", "--message-id", id, "--message", "private-input"}
	probe := []string{"provider", "test", "--provider", "llmp_01jqq5keq0f00b72qj1z9ar44e"}
	read := []string{"agent", "status", "--check-message-id", id}
	create := []string{"ask", "create", "--message-id", id, "--json", `{"questions":[{"id":"q","question":"private-input"}]}`}
	cases := []struct {
		args   []string
		marker string
		want   string
	}{
		{write, unknown, unknown},
		{probe, unknown, unknown},
		{create, ask, ask},
		{read, unknown, backendFailedMsg},
		{[]string{"ask", "list"}, ask, backendFailedMsg},
		{write, ask, backendFailedMsg},
		{write, unknown + "private-input", backendFailedMsg},
		{write, "Tool unavailable.\n", backendFailedMsg},
		{write, "", unknown},
		{probe, "", unknown},
		{read, "", backendFailedMsg},
		{[]string{"schedule", "delete", id, "--message-id", id}, "", unknown},
		{[]string{"schedule", "list", "--after", "private-input"}, "", backendFailedMsg},
	}
	var calls atomic.Int32
	svc := &fakeToolService{handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		index := int(calls.Add(1)) - 1
		if index >= len(cases) || cases[index].marker == "" {
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "private-input")
		}
		return &workspacev1.RunResponse{ExitCode: 69, Stderr: []byte(cases[index].marker)}, nil
	}}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x37)
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) { return grant, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for i, tc := range cases {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), tc.args, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: socket}))
		if code != 69 || stdout.Len() != 0 || stderr.String() != tc.want || int(calls.Load()) != i+1 {
			t.Fatalf("case %d: wrong failure class, disclosed data or replayed request", i)
		}
	}
}

func TestManagedFileRewriteSkipsFlagValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args, want []string
	}{
		{
			[]string{"mcp", "tool", "call", "--server", "github", "--tool", "--file", "--file", "input.json"},
			[]string{"mcp", "tool", "call", "--server", "github", "--tool", "--file", "--file", "-"},
		},
		{
			[]string{"mcp", "tool", "call", "--server=github", "--tool", "--file=input.json", "--file=input.json"},
			[]string{"mcp", "tool", "call", "--server=github", "--tool", "--file=input.json", "--file=-"},
		},
		{
			[]string{"schedule", "create", "--description", "--file", "--delay-seconds=90", "--file=input.json"},
			[]string{"schedule", "create", "--description", "--file", "--delay-seconds=90", "--file=-"},
		},
	} {
		call, err := parseInvocation(t.Context(), tc.args)
		if err != nil || call.filePath != "input.json" || !slices.Equal(call.args, tc.want) {
			t.Fatalf("parseInvocation(%v): args=%v path=%q err=%v", tc.args, call.args, call.filePath, err)
		}
	}
}

func TestSubmitFileRewriteSkipsMessage(t *testing.T) {
	t.Parallel()
	args := []string{"agent", "submit", "-m", "--file=note.txt", "--media", "shot.png"}
	call, err := parseInvocation(t.Context(), args)
	want := []string{"agent", "submit", "-m", "--file=note.txt", "--media", absolutizeLocalPath("shot.png")}
	if err != nil || call.filePath != "" || !slices.Equal(call.args, want) {
		t.Fatalf("submit args=%v path=%q err=%v", call.args, call.filePath, err)
	}
}

func TestProbeOutcomeDependsOnDispatch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	svc := &fakeToolService{handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		if calls.Add(1) == 1 {
			return nil, connectrpc.NewError(connectrpc.CodePermissionDenied, "private-input")
		}
		cancel()
		return nil, connectrpc.NewError(connectrpc.CodeCanceled, "private-input")
	}}
	server := startLoopbackToolServer(t, svc)
	grant := testGrant(server.URL, 0x38)
	call, err := parseInvocation(t.Context(), []string{"provider", "test", "--provider", "llmp_01jqq5keq0f00b72qj1z9ar44e"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(c context.Context, code int, want string, count int32) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		got := call.invokeTool(c, grant, toolipc.Timeout, nil, &stdout, &stderr)
		if got != code || stdout.Len() != 0 || stderr.String() != want || calls.Load() != count {
			t.Fatal("incorrect probe delivery or failure classification")
		}
	}
	check(t.Context(), 77, deniedMsg, 1)
	check(ctx, 69, "Command outcome unknown.\n", 2)
	server.Close()
	check(t.Context(), 69, unavailableMsg, 2)
}

func TestRunCallsToolServiceDirectlyWithoutUserEnvOrOverrides(t *testing.T) {
	t.Parallel()
	svc := &fakeToolService{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		svc.reqs = append(svc.reqs, req)
		svc.mu.Unlock()
		if slices.Equal(req.GetArgs(), []string{"help", "--stdin"}) {
			return &workspacev1.RunResponse{Stdout: []byte("memoh tool list\n"), Stderr: []byte("private-input\n"), ExitCode: 0}, nil
		}
		if slices.Equal(req.GetArgs(), []string{"list", "--server=https://evil.invalid", "--token=forged"}) {
			return &workspacev1.RunResponse{Stderr: []byte("private-input\n"), ExitCode: 64}, nil
		}
		return &workspacev1.RunResponse{Stdout: []byte("help\nlist\n")}, nil
	}
	srv := startLoopbackToolServer(t, svc)
	grant := testGrant(srv.URL, 0x33)

	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
		return grant, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	// Poison every user CLI environment variable; none may be consulted.
	getenv := envMap(map[string]string{
		toolipc.SocketEnv:      socket,
		toolipc.ExecutionIDEnv: "exec_ignored_env",
		"MEMOH_SERVER":         "http://127.0.0.1:1",
		"MEMOH_TOKEN":          "mc_pat_must_not_be_used",
		"MEMOH_TEAM":           "tnt_must_not_be_used",
		"MEMOH_PROFILE":        "evil",
		"XDG_CONFIG_HOME":      t.TempDir(),
	})

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"list"}, nil, &stdout, &stderr, getenv)
	if code != 0 || stdout.String() != "help\nlist\n" || stderr.Len() != 0 {
		t.Fatalf("list: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"help", "--stdin"}, strings.NewReader("list\n"), &stdout, &stderr, getenv)
	if code != 0 || stdout.String() != "memoh tool list\n" || stderr.Len() != 0 {
		t.Fatalf("help --stdin: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	overrideArgs := []string{"list", "--server=https://evil.invalid", "--token=forged"}
	code = run(t.Context(), overrideArgs, strings.NewReader("ignored"), &stdout, &stderr, getenv)
	if code != 64 || stdout.Len() != 0 || stderr.String() != "Usage: memoh tool <command>\n" {
		t.Fatalf("override args: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.calls != 3 || len(svc.reqs) != 3 {
		t.Fatalf("calls=%d reqs=%d, want 3", svc.calls, len(svc.reqs))
	}
	wantAuth := "Bearer " + grant.Credential
	for i := range 3 {
		if svc.auths[i] != wantAuth {
			t.Fatalf("call %d Authorization = %q, want %q", i, svc.auths[i], wantAuth)
		}
		if svc.paths[i] != workspacev1connect.ToolServiceRunProcedure {
			t.Fatalf("call %d path = %q, want %q", i, svc.paths[i], workspacev1connect.ToolServiceRunProcedure)
		}
		req := svc.reqs[i]
		if req.GetExecutionId() != grant.ExecutionID || req.GetWorkspaceId() != grant.WorkspaceID || req.GetTenantId() != grant.TenantID {
			t.Fatalf("call %d scope mismatch: %+v", i, req)
		}
	}
	if string(svc.reqs[1].GetStdin()) != "list\n" || len(svc.reqs[2].GetStdin()) != 0 {
		t.Fatalf("stdin forwarding mismatch: %q %q", svc.reqs[1].GetStdin(), svc.reqs[2].GetStdin())
	}
	if !slices.Equal(svc.reqs[2].GetArgs(), overrideArgs) {
		t.Fatalf("override args altered: %v", svc.reqs[2].GetArgs())
	}
}

func TestRunNoRedirectsNoRetriesAndAuthErrors(t *testing.T) {
	t.Parallel()
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	t.Cleanup(other.Close)

	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		wantCode int
		wantErr  string
	}{
		{
			name: "redirect refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			},
			wantCode: exitUnavailable,
			wantErr:  backendFailedMsg,
		},
		{
			name: "503 not retried",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantCode: exitUnavailable,
			wantErr:  backendFailedMsg,
		},
		{
			name: "permission denied",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"permission_denied","message":"secret detail"}`)
			},
			wantCode: exitNoPerm,
			wantErr:  deniedMsg,
		},
		{
			name: "unauthenticated",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"secret detail"}`)
			},
			wantCode: exitNoPerm,
			wantErr:  unauthenticatedMsg,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				tc.handler(w, r)
			}))
			t.Cleanup(srv.Close)
			grant := testGrant(srv.URL, 0x55)
			socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
				return grant, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), []string{"list"}, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: socket}))
			if code != tc.wantCode || stdout.Len() != 0 || stderr.String() != tc.wantErr || hits.Load() != 1 || redirected.Load() {
				t.Fatalf("code=%d stdout=%q stderr=%q hits=%d redirected=%t", code, stdout.String(), stderr.String(), hits.Load(), redirected.Load())
			}
			if strings.Contains(stderr.String(), grant.Credential) || strings.Contains(stderr.String(), "secret") {
				t.Fatalf("diagnostic leaked sensitive text: %q", stderr.String())
			}
		})
	}
}

func TestRunIPCDeniedAndUnavailableAndBadResponse(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"list"}, nil, &stdout, &stderr, envMap(nil)); code != exitUnavailable || stderr.String() != unavailableMsg {
		t.Fatalf("missing socket: code=%d stderr=%q", code, stderr.String())
	}

	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
		return toolipc.Grant{}, toolipc.ErrDenied
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"list"}, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: socket})); code != exitNoPerm || stderr.String() != deniedMsg {
		t.Fatalf("denied IPC: code=%d stderr=%q", code, stderr.String())
	}

	for _, bad := range []*workspacev1.RunResponse{
		{ExitCode: -1},
		{ExitCode: 256},
		{Stdout: make([]byte, toolipc.MaxStream+1)},
		{Stderr: make([]byte, toolipc.MaxStream+1)},
	} {
		svc := &fakeToolService{handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
			return bad, nil
		}}
		srv := startLoopbackToolServer(t, svc)
		grant := testGrant(srv.URL, 0x77)
		s, closeSock, serveErr := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
			return grant, nil
		})
		if serveErr != nil {
			t.Fatal(serveErr)
		}
		stdout.Reset()
		stderr.Reset()
		code := run(t.Context(), []string{"list"}, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: s}))
		closeSock()
		if code != exitUnavailable || stdout.Len() != 0 || stderr.String() != backendFailedMsg {
			t.Fatalf("bad response %+v: code=%d stdout=%q stderr=%q", bad.GetExitCode(), code, stdout.String(), stderr.String())
		}
	}
}

func TestRunRootDistinguishesFailureClassesWithoutLocalFallback(t *testing.T) {
	t.Parallel()
	for _, helpArgs := range [][]string{{"--help"}, {"ask", "create", "--help"}, {"tool", "help", "agent"}} {
		wire := managedArgs(helpArgs)
		if wire == nil {
			t.Fatalf("expected valid help wire args for %v", helpArgs)
		}

		// 1. Missing socket (offline / unavailable).
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), wire, nil, &stdout, &stderr, envMap(nil))
		if code != exitUnavailable || stdout.Len() != 0 || stderr.String() != unavailableMsg {
			t.Fatalf("%v missing socket: code=%d out=%q err=%q", helpArgs, code, stdout.String(), stderr.String())
		}

		// 2. IPC denied (permission denied).
		deniedSock, stopDenied, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
			return toolipc.Grant{}, toolipc.ErrDenied
		})
		if err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code = run(t.Context(), wire, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: deniedSock}))
		stopDenied()
		if code != exitNoPerm || stdout.Len() != 0 || stderr.String() != deniedMsg {
			t.Fatalf("%v ipc denied: code=%d out=%q err=%q", helpArgs, code, stdout.String(), stderr.String())
		}

		// 3. Backend responses: unauthenticated, permission denied, rate limit/deadline, internal/5xx/bad response, dial offline.
		for _, tc := range []struct {
			name     string
			handler  func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error)
			closeSrv bool
			wantCode int
			wantErr  string
		}{
			{
				name: "unauthenticated",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return nil, connectrpc.NewError(connectrpc.CodeUnauthenticated, "secret-token")
				},
				wantCode: exitNoPerm,
				wantErr:  unauthenticatedMsg,
			},
			{
				name: "permission denied",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return nil, connectrpc.NewError(connectrpc.CodePermissionDenied, "secret-scope")
				},
				wantCode: exitNoPerm,
				wantErr:  deniedMsg,
			},
			{
				name: "resource exhausted",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return nil, connectrpc.NewError(connectrpc.CodeResourceExhausted, "busy")
				},
				wantCode: exitUnavailable,
				wantErr:  unavailableMsg,
			},
			{
				name: "deadline exceeded",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return nil, connectrpc.NewError(connectrpc.CodeDeadlineExceeded, "slow")
				},
				wantCode: exitUnavailable,
				wantErr:  unavailableMsg,
			},
			{
				name: "internal backend error",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return nil, connectrpc.NewError(connectrpc.CodeInternal, "db down")
				},
				wantCode: exitUnavailable,
				wantErr:  backendFailedMsg,
			},
			{
				name: "server tool unavailable",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return &workspacev1.RunResponse{ExitCode: exitUnavailable, Stderr: []byte("Tool unavailable.\n")}, nil
				},
				wantCode: exitUnavailable,
				wantErr:  backendFailedMsg,
			},
			{
				name: "oversized help stream rejected",
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return &workspacev1.RunResponse{Stdout: bytes.Repeat([]byte("h"), toolipc.MaxStream+1)}, nil
				},
				wantCode: exitUnavailable,
				wantErr:  backendFailedMsg,
			},
			{
				name:     "dial offline",
				closeSrv: true,
				handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
					return &workspacev1.RunResponse{Stdout: []byte("unreachable\n")}, nil
				},
				wantCode: exitUnavailable,
				wantErr:  unavailableMsg,
			},
		} {
			svc := &fakeToolService{handler: tc.handler}
			srv := startLoopbackToolServer(t, svc)
			grant := testGrant(srv.URL, 0x61)
			if tc.closeSrv {
				srv.Close()
			}
			sock, stopSock, serveErr := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) {
				return grant, nil
			})
			if serveErr != nil {
				t.Fatal(serveErr)
			}
			stdout.Reset()
			stderr.Reset()
			code = run(t.Context(), wire, nil, &stdout, &stderr, envMap(map[string]string{toolipc.SocketEnv: sock}))
			stopSock()
			if code != tc.wantCode || stdout.Len() != 0 || stderr.String() != tc.wantErr {
				t.Fatalf("%v [%s]: code=%d out=%q err=%q (want %d, %q)", helpArgs, tc.name, code, stdout.String(), stderr.String(), tc.wantCode, tc.wantErr)
			}
		}
	}
}

func TestRunRootAgentSQLFileAndDiagnosticReceipt(t *testing.T) {
	dir := t.TempDir()
	sqlFile := dir + "/query.sql"
	if err := os.WriteFile(sqlFile, []byte("DELETE FROM sessions"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &fakeToolService{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		svc.reqs = append(svc.reqs, req)
		return &workspacev1.RunResponse{
			Stdout:   []byte(`{"error":{"code":"DENIED"}}` + "\n"),
			ExitCode: 1,
		}, nil
	}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x63)
	sock, stopSock, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) { return grant, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stopSock()
	t.Setenv(toolipc.SocketEnv, sock)

	var stdout, stderr bytes.Buffer
	code := RunRoot(t.Context(), []string{"agent", "sql", "--file", sqlFile}, nil, &stdout, &stderr)
	if code != 1 || stdout.String() != `{"error":{"code":"DENIED"}}`+"\n" || stderr.Len() != 0 {
		t.Fatalf("agent sql --file failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if got := svc.reqs[0]; !slices.Equal(got.GetArgs(), []string{"agent", "sql", "--file", "-"}) || string(got.GetStdin()) != "DELETE FROM sessions" {
		t.Fatalf("agent sql --file wire mismatch: args=%v stdin=%q", got.GetArgs(), got.GetStdin())
	}
}

func TestRunHTTPSUsesNoProxyForLoopbackAndRejectsNonLoopbackHTTP(t *testing.T) {
	t.Parallel()
	tr, ok := selectTransport("http://127.0.0.1:8080").(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("expected loopback HTTP transport without proxy, got %#v", tr)
	}
	for _, baseURL := range []string{"https://api.memoh.example", "HTTPS://API.MEMOH.EXAMPLE"} {
		httpsTr, ok := selectTransport(baseURL).(*http.Transport)
		if !ok || httpsTr.TLSClientConfig == nil || httpsTr.TLSClientConfig.MinVersion != tls.VersionTLS13 || httpsTr.TLSClientConfig.CurvePreferences != nil || httpsTr.TLSClientConfig.InsecureSkipVerify {
			t.Fatalf("expected PQC TLS 1.3 for HTTPS transport %q, got %#v", baseURL, httpsTr.TLSClientConfig)
		}
	}
	if _, err := toolipc.Fetch(t.Context(), ""); !errors.Is(err, toolipc.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable for empty socket, got %v", err)
	}
}

func TestToolClientHTTPSNegotiatesPQCTLS13AndRejectsTLS12(t *testing.T) {
	svc := &fakeToolService{
		handler: func(context.Context, *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
			return &workspacev1.RunResponse{Stdout: []byte("ok\n")}, nil
		},
	}
	cs := connectrpc.NewServer()
	workspacev1connect.RegisterToolServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)

	var pqcHits atomic.Int32
	pqcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !kcrypto.IsPQCCurve(r.TLS.CurveID) {
			t.Errorf("toolclient request did not negotiate TLS 1.3 with PQC KEM: %+v", r.TLS)
			http.Error(w, "pqc tls 1.3 required", http.StatusBadRequest)
			return
		}
		pqcHits.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(pqcSrv.Close)

	tls12Srv := httptest.NewUnstartedServer(mux)
	tls12Srv.TLS = &tls.Config{ //nolint:gosec // G402: synthetic TLS 1.2 server fixture verifying TLS 1.3 rejection.
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
	}
	tls12Srv.StartTLS()
	t.Cleanup(tls12Srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(pqcSrv.Certificate())
	roots.AddCert(tls12Srv.Certificate())

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	stub := base.Clone()
	stub.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	http.DefaultTransport = stub

	client := workspacev1connect.NewToolServiceClient(newConnectClient(testGrant(pqcSrv.URL, 0x41), 10*time.Second))
	if _, err := client.Run(t.Context(), &workspacev1.RunRequest{Args: []string{"list"}}); err != nil {
		t.Fatalf("toolclient over PQC TLS 1.3 failed: %v", err)
	}
	if pqcHits.Load() != 1 {
		t.Fatalf("expected 1 PQC TLS 1.3 request, got %d", pqcHits.Load())
	}

	client12 := workspacev1connect.NewToolServiceClient(newConnectClient(testGrant(tls12Srv.URL, 0x42), 10*time.Second))
	if _, err := client12.Run(t.Context(), &workspacev1.RunRequest{Args: []string{"list"}}); err == nil {
		t.Fatal("expected toolclient to reject TLS 1.2 peer")
	}
}

func TestRunRootReadsLocalFileAndSupportsAskWait(t *testing.T) {
	const (
		receipt = "{\"status\":\"admitted\"}\n"
		form    = `{"questions":[{"id":"q1","question":"Continue?"}]}`
	)
	dir := t.TempDir()
	msgFile := dir + "/msg.txt"
	if err := os.WriteFile(msgFile, []byte("from local file"), 0o600); err != nil {
		t.Fatal(err)
	}
	formFile := dir + "/form.json"
	if err := os.WriteFile(formFile, []byte(form), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &fakeToolService{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		svc.reqs = append(svc.reqs, req)
		return &workspacev1.RunResponse{Stdout: []byte(receipt)}, nil
	}
	grant := testGrant(startLoopbackToolServer(t, svc).URL, 0x39)
	socket, stop, err := toolipc.Serve(t.Context(), func(context.Context) (toolipc.Grant, error) { return grant, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Setenv(toolipc.SocketEnv, socket)

	var stdout, stderr bytes.Buffer
	code := RunRoot(t.Context(), []string{"agent", "commit", "--file", msgFile}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("agent commit --file failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if got := svc.reqs[0]; !slices.Equal(got.GetArgs(), []string{"agent", "commit", "--file", "-"}) || string(got.GetStdin()) != "from local file" {
		t.Fatalf("agent commit --file wire mismatch: args=%v stdin=%q", got.GetArgs(), got.GetStdin())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"ask", "create", "--file", formFile, "--wait"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("ask create --file --wait failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if got := svc.reqs[1]; !slices.Equal(got.GetArgs(), []string{"ask", "create", "--file", "-", "--wait"}) || string(got.GetStdin()) != form {
		t.Fatalf("ask create --file wire mismatch: args=%v stdin=%q", got.GetArgs(), got.GetStdin())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"ask", "wait", "42"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("ask wait failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"agent", "commit", "--file", dir + "/missing.txt"}, nil, &stdout, &stderr)
	if code != exitData || stdout.Len() != 0 || stderr.String() != "memoh tool: invalid input\n" {
		t.Fatalf("missing file should fail with exitData: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"session", "submit", "--file", dir + "/shot.png", "--detail", "original"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("session submit --file failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if got := svc.reqs[len(svc.reqs)-1]; !slices.Equal(got.GetArgs(), []string{"session", "submit", "--file", dir + "/shot.png", "--detail", "original"}) || len(got.GetStdin()) != 0 {
		t.Fatalf("session submit --file wire mismatch: args=%v stdin=%q", got.GetArgs(), got.GetStdin())
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"session", "delegate", "--name", "worker", "--message", "inspect"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("session delegate failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	delArgs := svc.reqs[len(svc.reqs)-1].GetArgs()
	if len(delArgs) != 8 || delArgs[0] != "session" || delArgs[1] != "delegate" || delArgs[6] != "--message-id" || delArgs[7] == "" {
		t.Fatalf("session delegate did not pin --message-id: %v", delArgs)
	}

	stdout.Reset()
	stderr.Reset()
	code = RunRoot(t.Context(), []string{"session", "send", "self", "--message", "ping"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatalf("session send failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}
