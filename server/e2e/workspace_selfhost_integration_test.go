//go:build linux || darwin

package e2e_test

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// Start with an empty database. Only the installed server reads the tenant
// configuration, migrates the database and assembles the release flags.
func TestWorkspaceStandaloneEnrollment(t *testing.T) {
	stack := harness.StartEmpty(t)
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	t.Cleanup(func() { _ = listener.Close() })
	base := origin.String()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	browser := harness.Browser{PublicClients: harness.NewPublicClients(client, base), Client: client, Cookies: jar, Origin: origin}
	rpc := rpckit.NewClient(client, base)
	owner := workspacev1connect.NewWorkspaceServiceClient(rpc)
	start := standaloneWorkspaceServer(t, stack, origin)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	server := start("")
	tenant := registerPasswordUser(t, browser, "enroll@example.com", selfHostInitialPassword, "Machine Owner", "").GetActiveTenantId()
	asOwner := func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) }
	_, err = owner.ListWorkspaces(asOwner(), &workspacev1.ListWorkspacesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, workspacepub.CodeFeatureBlocked)
	if status := server.stop(t); status != 0 {
		t.Fatalf("server shutdown: %d", status)
	}
	unlisted := start(iampub.NewTenantID().String())
	_, err = owner.ListWorkspaces(asOwner(), &workspacev1.ListWorkspacesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, workspacepub.CodeFeatureBlocked)
	if status := unlisted.stop(t); status != 0 {
		t.Fatalf("server shutdown: %d", status)
	}
	enabled := start(tenant)
	created, err := owner.CreateWorkspace(asOwner(), &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "builder"})
	id := harness.Must(t, created, err).GetWorkspace().GetId()
	page, err := owner.ListWorkspaces(asOwner(), &workspacev1.ListWorkspacesRequest{})
	items := harness.Must(t, page, err).GetItems()
	if len(items) != 1 || items[0].GetId() != id || items[0].GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("new registration must be discoverable before connecting")
	}
	f := &memohdFixture{
		owner: owner, processes: workspacev1connect.NewProcessServiceClient(rpc), asOwner: asOwner, workspaceID: items[0].GetId(),
		bin: buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(), pg: stack.DB.OpenSuperuser(t),
	}
	f.checkReenrollment(t, base)
	if status := enabled.stop(t); status != 0 {
		t.Fatalf("server shutdown: %d", status)
	}
}

func standaloneWorkspaceServer(t *testing.T, stack harness.Stack, origin *url.URL) func(string) *workspaceTestProcess {
	t.Helper()
	bin := buildWorkspaceBinary(t, "./server/cmd/memoh-oss")
	secret := rand.Text() + rand.Text()
	return func(tenant string) *workspaceTestProcess {
		t.Helper()
		path := filepath.Join(t.TempDir(), "oss.yaml")
		settings := "edge:\n  allow_local_plain_http: true\n  trusted_origins: [" + origin.String() + "]\n"
		if tenant != "" {
			settings += "workspace:\n  enabled_tenant_ids: [" + tenant + "]\n"
		}
		if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), bin, "-config", path) //nolint:gosec // G204: executes only the locally built server with a test-owned config.
		cmd.Dir = filepath.Dir(path)
		cmd.Env = []string{
			"MEMOH_PUBLIC_HTTP__ADDR=" + origin.Host, "MEMOH_SECURITY__SECRET_KEY=" + secret,
			"MEMOH_DB__DSN=" + stack.API.DB.DSN.ExposeSecret(), "MEMOH_WORKER_DB__DSN=" + stack.WorkerDB.DSN.ExposeSecret(),
			"MEMOH_MIGRATOR__DSN=" + stack.Migrator.DSN.ExposeSecret(),
			"MEMOH_IAM__PUBLIC_BASE_URL=" + origin.String(), "MEMOH_IAM__FRONTEND_BASE_URL=" + origin.String(),
		}
		server := startWorkspaceBinary(t, cmd)
		probe := &http.Client{Timeout: time.Second}
		waitFor(t, "standalone server readiness", func() bool {
			select {
			case <-server.done:
				t.Fatalf("server stopped before readiness: %d", server.cmd.ProcessState.ExitCode())
			default:
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.String()+"/readyz", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := probe.Do(req)
			if err != nil {
				return false
			}
			_ = response.Body.Close()
			return response.StatusCode == http.StatusOK
		})
		return server
	}
}

func (f *memohdFixture) checkReenrollment(t *testing.T, base string) {
	t.Helper()
	project := t.TempDir()
	connectMachine := func() *workspaceTestProcess {
		t.Helper()
		issued, err := f.owner.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
		f.credential = harness.Must(t, issued, err)
		daemon := f.startAt(t, base, "--workdir", project, "--file-root", project)
		waitFor(t, "registered machine capabilities", func() bool {
			details, err := f.owner.GetWorkspace(f.asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
			env := harness.Must(t, details, err).GetWorkspace().GetEnvironment()
			return env.GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE && env.GetProcess() && env.GetFiles()
		})
		return daemon
	}
	first := connectMachine()
	before := f.runToEnd(t, first, "sh", "-c", "echo first >> runs; exit 7")
	waitFor(t, "first result acknowledgment", func() bool { return f.pendingEvents(t) == 0 })
	revoked, err := f.owner.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	if first.wait(t) != memohdExitNoPerm || f.startAt(t, base).wait(t) != memohdExitNoPerm {
		t.Fatal("revoked machine stayed connected or reconnected")
	}
	offline, err := f.owner.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	if items := harness.Must(t, offline, err).GetItems(); len(items) != 1 || items[0].GetId() != f.workspaceID || items[0].GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("revocation must leave the offline registration intact")
	}
	next := connectMachine()
	after := f.runToEnd(t, next, "sh", "-c", "echo second >> runs")
	original := f.waitForProcess(t, before.GetRef())
	if original.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_EXIT || original.GetExitCode() != 7 || after.GetRef() == before.GetRef() || after.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_EXIT || after.ExitCode == nil || after.GetExitCode() != 0 {
		t.Fatal("expected distinct results across credential replacement")
	}
	if data, err := os.ReadFile(filepath.Join(project, "runs")); err != nil || string(data) != "first\nsecond\n" || f.processCount(t) != 2 {
		t.Fatal("expected one execution per request on the same project")
	}
	f.requireNoSpawnTask(t)
	if next.stop(t) != 0 {
		t.Fatal("daemon shutdown failed")
	}
}
