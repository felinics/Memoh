//go:build linux || darwin

package toolclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestRunCallsToolServiceDirectlyWithoutUserEnvOrOverrides(t *testing.T) {
	t.Parallel()
	svc := &fakeToolService{}
	svc.handler = func(_ context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
		svc.mu.Lock()
		svc.reqs = append(svc.reqs, req)
		svc.mu.Unlock()
		if slices.Equal(req.GetArgs(), []string{"help", "--stdin"}) {
			return &workspacev1.RunResponse{Stdout: []byte("memoh tool list\n"), Stderr: []byte("note\n"), ExitCode: 0}, nil
		}
		if slices.Equal(req.GetArgs(), []string{"list", "--server=https://evil.invalid", "--token=forged"}) {
			return &workspacev1.RunResponse{Stderr: []byte("Usage: memoh tool\n"), ExitCode: 64}, nil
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
	if code != 0 || stdout.String() != "memoh tool list\n" || stderr.String() != "note\n" {
		t.Fatalf("help --stdin: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	overrideArgs := []string{"list", "--server=https://evil.invalid", "--token=forged"}
	code = run(t.Context(), overrideArgs, strings.NewReader("ignored"), &stdout, &stderr, getenv)
	if code != 64 || stdout.Len() != 0 || stderr.String() != "Usage: memoh tool\n" {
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
			wantErr:  unavailableMsg,
		},
		{
			name: "503 not retried",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantCode: exitUnavailable,
			wantErr:  unavailableMsg,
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
			wantErr:  deniedMsg,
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
		if code != exitUnavailable || stdout.Len() != 0 || stderr.String() != unavailableMsg {
			t.Fatalf("bad response %+v: code=%d stdout=%q stderr=%q", bad.GetExitCode(), code, stdout.String(), stderr.String())
		}
	}
}

func TestRunHTTPSUsesNoProxyForLoopbackAndRejectsNonLoopbackHTTP(t *testing.T) {
	t.Parallel()
	tr, ok := selectTransport("http://127.0.0.1:8080").(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("expected loopback HTTP transport without proxy, got %#v", tr)
	}
	httpsTr, ok := selectTransport("https://api.memoh.example").(*http.Transport)
	if !ok || httpsTr.TLSClientConfig == nil || httpsTr.TLSClientConfig.MinVersion != 0x0304 {
		t.Fatalf("expected TLS 1.3 for HTTPS transport, got %#v", httpsTr.TLSClientConfig)
	}
	if _, err := toolipc.Fetch(t.Context(), ""); !errors.Is(err, toolipc.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable for empty socket, got %v", err)
	}
}
