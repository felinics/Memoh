//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type terminalTools struct {
	t        *testing.T
	grant    toolipc.Grant
	requests chan []string
}

func (s *terminalTools) Run(ctx context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok || info.RequestHeader().Get("Authorization") != "Bearer "+s.grant.Credential || info.RequestHeader().Get(httpkit.DefaultTenantHeader) != "" {
		s.t.Error("tool request did not use only the terminal credential")
	}
	if req.GetExecutionId() != s.grant.ExecutionID || req.GetWorkspaceId() != s.grant.WorkspaceID || req.GetTenantId() != s.grant.TenantID || len(req.GetStdin()) != 0 {
		s.t.Error("tool request did not use the granted terminal scope")
	}
	select {
	case s.requests <- req.GetArgs():
	default:
		s.t.Error("unexpected extra tool request")
	}
	if args := req.GetArgs(); len(args) > 0 {
		switch args[0] {
		case "session", "provider", "schedule":
			return &workspacev1.RunResponse{Stdout: []byte("{\"items\":[]}\n")}, nil
		case "agent":
			return &workspacev1.RunResponse{Stdout: []byte("{\"turn_clock\":1}\n")}, nil
		case "ask":
			if args[1] == "list" {
				return &workspacev1.RunResponse{Stdout: []byte("{\"items\":[],\"revert_clock\":0}\n")}, nil
			}
			return &workspacev1.RunResponse{Stdout: []byte("{\"ask_id\":\"1\",\"status\":\"pending\",\"revert_clock\":0}\n")}, nil
		}
	}
	return &workspacev1.RunResponse{Stdout: []byte("managed\n")}, nil
}

func startTerminalTools(t *testing.T) *terminalTools {
	t.Helper()
	credential, ok := toolipc.EncodeCredential(bytes.Repeat([]byte{0x34}, toolipc.CredentialSize))
	if !ok {
		t.Fatal("invalid test credential")
	}
	svc := &terminalTools{
		t: t, requests: make(chan []string, 1),
		grant: toolipc.Grant{Credential: credential, ExecutionID: "exec_tool", WorkspaceID: "wrk_tool", TenantID: "tnt_tool"},
	}
	server := connect.NewServer()
	workspacev1connect.RegisterToolServiceHandler(server, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	ts := httptest.NewTestServer(t, mux)
	ts.Start()
	svc.grant.BaseURL = ts.URL
	return svc
}

func TestInstalledManagedCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-p", "1", "-o")
	build.Args = append(build.Args, filepath.Join(dir, "memoh"), ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build memoh: %v\n%s", err, out)
	}
	invoke := func(env []string, command string, want int) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "./memoh")
		cmd.Dir = dir
		cmd.Args = append(cmd.Args, strings.Fields(command)...)
		cmd.Env = append([]string{"XDG_CONFIG_HOME=" + home, "HOME=" + home}, env...)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		for _, forbidden := range []string{"mc_pat_test", "MEMOH_TOKEN", "auth login", "memohctl", "XDG_CONFIG_HOME"} {
			if strings.Contains(out.String()+diag.String(), forbidden) {
				t.Fatalf("%s exposed management output", command)
			}
		}
		if want == 0 {
			if err != nil || diag.Len() != 0 {
				t.Fatalf("%s: %v, stderr=%q", command, err, diag.String())
			}
		} else if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != want || out.Len() != 0 || diag.Len() == 0 {
			t.Fatalf("%s: want exit %d, got %v, stdout=%q stderr=%q", command, want, err, out.String(), diag.String())
		}
		return out.String()
	}

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("managed CLI contacted a personal server")
	}))
	srv.Start()
	user := []string{"MEMOH_TOKEN=mc_pat_test", "MEMOH_SERVER=" + srv.URL, "MEMOH_TEAM=tnt_test"}
	emptySocket := append(slices.Clone(user), toolipc.SocketEnv+"=")
	for _, env := range [][]string{user, emptySocket} {
		for _, command := range []string{
			"-h", "--help", "tool list", "ask list", "session list", "agent status --agent 018f8d35-2e33-72ce-a8e9-1a1a8f217046", "provider list", "schedule list",
			"session spawn --help", "agent status --help", "provider models list --help", "provider test --help", "tool help list",
		} {
			invoke(env, command, 69)
		}
	}

	svc := startTerminalTools(t)
	var grants atomic.Int32
	var revoked atomic.Bool
	socket, stop, err := toolipc.Serve(ctx, func(peer context.Context) (toolipc.Grant, error) {
		grants.Add(1)
		if toolipc.PeerPID(peer) <= 0 || revoked.Load() {
			return toolipc.Grant{}, toolipc.ErrDenied
		}
		return svc.grant, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	managed := append(slices.Clone(user), toolipc.SocketEnv+"="+socket, toolipc.ExecutionIDEnv+"=exec_ignored", "MEMOH_PROFILE=missing", "MEMOH_CONFIG=missing")
	cases := []struct{ command, wire string }{
		{"--help", "--help"},
		{"-h", "--help"},
		{"tool list --json", "list --json"},
		{"tool help", "help"},
		{"tool help list", "help list"},
		{"tool help ask", "help ask"},
		{"ask --help", "help ask"},
		{"ask -h", "help ask"},
		{"ask create --json {}", "ask create --json {}"},
		{"ask get 1", "ask get 1"},
		{"ask list", "ask list"},
		{"session list", "session list"},
		{"session spawn --help", "help session spawn"},
		{"agent status --help", "help agent status"},
		{"agent status --agent 018f8d35-2e33-72ce-a8e9-1a1a8f217046", "agent status --agent 018f8d35-2e33-72ce-a8e9-1a1a8f217046"},
		{"provider list", "provider list"},
		{"provider models list --help", "help provider models list"},
		{"provider test --help", "help provider test"},
		{"schedule list", "schedule list"},
	}
	for _, tc := range cases {
		want := "managed\n"
		switch tc.command {
		case "session list", "provider list", "schedule list":
			want = "{\"items\":[]}\n"
		case "agent status --agent 018f8d35-2e33-72ce-a8e9-1a1a8f217046":
			want = "{\"turn_clock\":1}\n"
		case "ask create --json {}", "ask get 1":
			want = "{\"ask_id\":\"1\",\"status\":\"pending\",\"revert_clock\":0}\n"
		case "ask list":
			want = "{\"items\":[],\"revert_clock\":0}\n"
		}
		if got := invoke(managed, tc.command, 0); got != want {
			t.Fatalf("%s did not use the managed channel", tc.command)
		}
		select {
		case got := <-svc.requests:
			if !slices.Equal(got, strings.Fields(tc.wire)) {
				t.Fatalf("%s: got %q, want %s", tc.command, got, tc.wire)
			}
		default:
			t.Fatalf("%s did not reach ToolService", tc.command)
		}
	}
	revoked.Store(true)
	invoke(managed, "ask list", 77)
	for _, env := range [][]string{user, managed, emptySocket} {
		for _, command := range []string{
			"agent session list", "agent provider list", "agent tool list", "session submit",
			"tool ask list", "auth status", "profile list", "team list", "inbox list", "auth login",
			"--server " + srv.URL + " session list", "--team tnt_test tool list", "--profile local auth status", "-- session list",
		} {
			invoke(env, command, 64)
		}
	}
	if len(svc.requests) != 0 || int(grants.Load()) != len(cases)+1 {
		t.Fatal("unexpected fallback, discovery or delegated request")
	}
}
