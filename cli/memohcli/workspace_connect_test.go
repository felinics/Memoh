package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type fakeConnectService struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
	lastReq    *workspacev1.CreateConnectTokenRequest
	lastAuth   string
	lastTenant string
	response   *workspacev1.CreateConnectTokenResponse
}

func (f *fakeConnectService) CreateConnectToken(_ context.Context, req *workspacev1.CreateConnectTokenRequest) (*workspacev1.CreateConnectTokenResponse, error) {
	f.lastReq = req
	return f.response, nil
}

func TestWorkspaceConnectIssuesOneLineCommand(t *testing.T) {
	t.Parallel()

	tenantID := iampub.NewTenantID().String()
	expires := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	svc := &fakeConnectService{
		response: &workspacev1.CreateConnectTokenResponse{
			EnrollmentId: "wen_01j9bjq7rkf0tbgt3a5c7w2ncd",
			Token:        "mc_enr_live_fake_token_123456",
			ServerOrigin: "http://127.0.0.1:18080",
			Command:      "memoh daemon connect --server http://127.0.0.1:18080 --token mc_enr_live_fake_token_123456 --name 'my-laptop' --workdir '/work/repo'",
			ExpiresAt:    timestamppb.New(expires),
			Name:         "my-laptop",
		},
	}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.lastAuth = r.Header.Get("Authorization")
		svc.lastTenant = r.Header.Get(httpkit.DefaultTenantHeader)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(string) string { return "" }

	code := app.Run(t.Context(), []string{
		"workspace", "connect",
		"--server", srv.URL,
		"--team", tenantID,
		"--token", "mc_pat_test_token",
		"--name", "my-laptop",
		"--workdir", "/work/repo",
	})
	if code != clikit.ExitOK {
		t.Fatalf("exit=%d want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != svc.response.GetCommand() {
		t.Fatalf("stdout = %q, want %q", stdout.String(), svc.response.GetCommand())
	}
	if svc.lastAuth != "Bearer mc_pat_test_token" || svc.lastTenant != tenantID {
		t.Fatalf("headers auth=%q tenant=%q", svc.lastAuth, svc.lastTenant)
	}
	if svc.lastReq == nil || svc.lastReq.GetOwnerScope() != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER || svc.lastReq.GetName() != "my-laptop" || svc.lastReq.GetWorkdir() != "/work/repo" || svc.lastReq.GetServerOrigin() != srv.URL {
		t.Fatalf("unexpected request: %+v", svc.lastReq)
	}

	stdout.Reset()
	stderr.Reset()
	code = app.Run(t.Context(), []string{
		"workspace", "connect",
		"--server", srv.URL,
		"--team", tenantID,
		"--token", "mc_pat_test_token",
		"--scope", "tenant", "--json",
	})
	if svc.lastReq.GetOwnerScope() != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		t.Fatal("missing tenant scope")
	}
	if code != clikit.ExitOK {
		t.Fatalf("json exit=%d stderr=%q", code, stderr.String())
	}
	var parsed struct {
		EnrollmentID string `json:"enrollment_id"`
		Server       string `json:"server"`
		Command      string `json:"command"`
		ExpiresAt    string `json:"expires_at"`
		Name         string `json:"name"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal json: %v (%s)", err, stdout.String())
	}
	if parsed.EnrollmentID != svc.response.GetEnrollmentId() || parsed.Command != svc.response.GetCommand() || parsed.ExpiresAt != "2026-12-29T10:00:00Z" {
		t.Fatalf("unexpected json payload: %+v", parsed)
	}
}

func TestWorkspaceConnectHelpAndAuthRequirement(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(string) string { return "" }

	if code := app.Run(t.Context(), []string{"workspace", "connect", "--help"}); code != clikit.ExitOK {
		t.Fatalf("--help exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "--name") || !strings.Contains(stdout.String(), "--workdir") {
		t.Fatalf("help missing flags:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect", "--describe"}); code != clikit.ExitOK {
		t.Fatalf("--describe exit=%d stderr=%q", code, stderr.String())
	}
	var desc struct {
		Annotations clikit.Annotations `json:"annotations"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &desc); err != nil {
		t.Fatalf("unmarshal describe: %v", err)
	}
	if !desc.Annotations.RequiresAuth {
		t.Fatalf("expected RequiresAuth annotation, got %+v", desc.Annotations)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect"}); code != clikit.ExitConfig {
		t.Fatalf("unauthenticated exit=%d want ExitConfig (%d)", code, clikit.ExitConfig)
	}
}
