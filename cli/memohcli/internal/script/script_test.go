package script

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type compositeProcServer struct {
	workspacev1connect.UnimplementedProcessControlServiceHandler
	lastGet  *workspacev1.GetProcessRequest
	lastKill *workspacev1.KillProcessRequest
	lastRead *workspacev1.ReadOutputRequest
	lastSend *workspacev1.SendInputRequest
}

func TestScriptCommandHelpAndWorkspaceFlagAlias(t *testing.T) {
	t.Parallel()
	cmd := NewCommand(&runtime.Runtime{})
	for _, subName := range []string{"spawn", "read", "write"} {
		sub := cmd.Find(subName)
		if sub == nil {
			t.Fatalf("missing subcommand %q", subName)
		}
		var hasEnv, hasWorkspace bool
		for _, f := range sub.Flags {
			if strings.Contains(f.Description, "wrk_") {
				t.Fatalf("subcommand %q flag %q still documents legacy wrk_ prefix: %q", subName, f.Name, f.Description)
			}
			switch f.Name {
			case flagEnv:
				hasEnv = true
				if !strings.Contains(f.Description, "wks_") {
					t.Fatalf("subcommand %q --env description missing wks_ prefix: %q", subName, f.Description)
				}
			case flagWorkspace:
				hasWorkspace = true
			}
		}
		if !hasEnv || !hasWorkspace {
			t.Fatalf("subcommand %q missing env/workspace flags: hasEnv=%t hasWorkspace=%t", subName, hasEnv, hasWorkspace)
		}
	}

	runResolve := func(args ...string) (string, error) {
		var got string
		app := clikit.NewApp("memoh", "")
		app.DisableDefaultGlobalFlags = true
		app.Root.Add(&clikit.Command{
			Name: "check",
			Flags: []clikit.FlagSpec{
				{Name: flagEnv, Type: clikit.FlagString},
				{Name: flagWorkspace, Type: clikit.FlagString},
			},
			Run: func(_ context.Context, inv *clikit.Invocation) error {
				var err error
				got, err = resolveWorkspaceFlag(inv)
				return err
			},
		})
		err := app.Execute(t.Context(), append([]string{"check"}, args...))
		return got, err
	}

	if id, err := runResolve("--env", "wks_01abc"); err != nil || id != "wks_01abc" {
		t.Fatalf("--env failed: got=(%q, %v)", id, err)
	}
	if id, err := runResolve("--workspace", "wks_01xyz"); err != nil || id != "wks_01xyz" {
		t.Fatalf("--workspace alias failed: got=(%q, %v)", id, err)
	}
	if _, err := runResolve(); err == nil {
		t.Fatal("expected error when neither --env nor --workspace is provided")
	}
	if _, err := runResolve("--env", "wks_01a", "--workspace", "wks_01b"); err == nil {
		t.Fatal("expected error when both --env and --workspace are provided")
	}
}

func (s *compositeProcServer) GetProcess(_ context.Context, req *workspacev1.GetProcessRequest) (*workspacev1.GetProcessResponse, error) {
	s.lastGet = req
	return &workspacev1.GetProcessResponse{Process: &workspacev1.Process{WorkspaceId: req.GetWorkspaceId(), ExecutionId: req.GetExecutionId()}}, nil
}

func (s *compositeProcServer) KillProcess(_ context.Context, req *workspacev1.KillProcessRequest) (*workspacev1.KillProcessResponse, error) {
	s.lastKill = req
	return &workspacev1.KillProcessResponse{}, nil
}

func (s *compositeProcServer) ReadOutput(_ context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	s.lastRead = req
	return &workspacev1.ReadOutputResponse{Data: []byte("ok\n")}, nil
}

func (s *compositeProcServer) SendInput(_ context.Context, req *workspacev1.SendInputRequest) (*workspacev1.SendInputResponse, error) {
	s.lastSend = req
	return &workspacev1.SendInputResponse{Outcome: workspacev1.OperationOutcome_OPERATION_OUTCOME_OK}, nil
}

func TestScriptCompositeRunReferenceParsingAndConflicts(t *testing.T) {
	t.Parallel()
	svc := &compositeProcServer{}
	cs := connect.NewServer()
	workspacev1connect.RegisterProcessControlServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	run := func(args ...string) (int, string) {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(NewCommand(rt))
		if err := clikit.Validate(app); err != nil {
			t.Fatalf("clikit.Validate: %v", err)
		}
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		full := slices.Concat([]string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1"}, args)
		return app.Run(t.Context(), full), diag.String()
	}

	// details: composite and legacy two-arg forms.
	for _, args := range [][]string{
		{"script", "details", "wks_alpha:exec_123"},
		{"script", "details", "wks_alpha", "exec_123"},
	} {
		if code, diag := run(args...); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, diag)
		}
		if svc.lastGet.GetWorkspaceId() != "wks_alpha" || svc.lastGet.GetExecutionId() != "exec_123" {
			t.Fatalf("%v sent %+v", args, svc.lastGet)
		}
	}

	// kill: composite and legacy two-arg forms.
	for _, args := range [][]string{
		{"script", "kill", "wks_alpha:exec_123"},
		{"script", "kill", "wks_alpha", "exec_123"},
	} {
		if code, diag := run(args...); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, diag)
		}
		if svc.lastKill.GetWorkspaceId() != "wks_alpha" || svc.lastKill.GetExecutionId() != "exec_123" {
			t.Fatalf("%v sent %+v", args, svc.lastKill)
		}
	}

	// read: composite positional, composite --run, and legacy --workspace + --run.
	for _, args := range [][]string{
		{"script", "read", "wks_alpha:exec_123", "--offset", "5"},
		{"script", "read", "--run", "wks_alpha:exec_123", "--offset", "5"},
		{"script", "read", "--workspace", "wks_alpha", "--run", "exec_123", "--offset", "5"},
	} {
		if code, diag := run(args...); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, diag)
		}
		if svc.lastRead.GetWorkspaceId() != "wks_alpha" || svc.lastRead.GetExecutionId() != "exec_123" || svc.lastRead.GetByteOffset() != 5 {
			t.Fatalf("%v sent %+v", args, svc.lastRead)
		}
	}

	// write: composite positional, composite --eof, and legacy flag form with literal colons in chars.
	if code, diag := run("script", "write", "wks_alpha:exec_123", "hello\n"); code != clikit.ExitOK {
		t.Fatalf("composite write exit=%d stderr=%s", code, diag)
	}
	if svc.lastSend.GetWorkspaceId() != "wks_alpha" || svc.lastSend.GetExecutionId() != "exec_123" || string(svc.lastSend.GetData()) != "hello\n" {
		t.Fatalf("unexpected composite write req: %+v", svc.lastSend)
	}
	if code, diag := run("script", "write", "wks_alpha:exec_123", "--eof"); code != clikit.ExitOK {
		t.Fatalf("composite write --eof exit=%d stderr=%s", code, diag)
	}
	if string(svc.lastSend.GetData()) != "\x04" {
		t.Fatalf("composite write --eof data = %q", svc.lastSend.GetData())
	}
	if code, diag := run("script", "write", "--env", "wks_alpha", "--run", "exec_123", "wks_other:exec_other"); code != clikit.ExitOK {
		t.Fatalf("flag write with colon payload exit=%d stderr=%s", code, diag)
	}
	if svc.lastSend.GetWorkspaceId() != "wks_alpha" || svc.lastSend.GetExecutionId() != "exec_123" || string(svc.lastSend.GetData()) != "wks_other:exec_other" {
		t.Fatalf("flag write misinterpreted payload as composite ref: %+v", svc.lastSend)
	}

	// Conflict and malformed composite rejections.
	for _, bad := range [][]string{
		{"script", "details", "wks_alpha:exec_123", "exec_other"},
		{"script", "details", "bad:exec_123"},
		{"script", "kill", "wks_alpha:bad"},
		{"script", "read", "wks_alpha:exec_123", "--workspace", "wks_alpha"},
		{"script", "read", "--env", "wks_alpha", "--run", "wks_alpha:exec_123"},
		{"script", "write", "--env", "wks_alpha", "wks_alpha:exec_123", "hi"},
		{"script", "write", "--env", "wks_alpha", "--run", "wks_alpha:exec_123", "hi"},
		{"script", "write", "bad:exec_123", "hi"},
	} {
		if code, _ := run(bad...); code != clikit.ExitUsage {
			t.Errorf("invalid %v exit=%d, want %d", bad, code, clikit.ExitUsage)
		}
	}
}
