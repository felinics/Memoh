//go:build linux || darwin

package e2e_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// Start with an empty database. Only the installed server reads the tenant
// configuration, migrates the database and assembles the release flags.
func TestWorkspaceStandaloneEnrollment(t *testing.T) {
	redisCfg := redistest.Connect(t).NewConfig()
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
	start := standaloneWorkspaceServer(t, stack, origin, &redisCfg)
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
	created, err := owner.RegisterMachine(asOwner(), &workspacev1.RegisterMachineRequest{Name: "builder"})
	id := harness.Must(t, created, err).GetWorkspace().GetId()
	page, err := owner.ListWorkspaces(asOwner(), &workspacev1.ListWorkspacesRequest{})
	items := harness.Must(t, page, err).GetItems()
	if len(items) != 1 || items[0].GetId() != id || items[0].GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("new registration must be discoverable before connecting")
	}
	f := &memohdFixture{
		workspaces:  owner,
		credentials: workspacev1connect.NewMachineCredentialServiceClient(rpc),
		processes:   workspacev1connect.NewProcessControlServiceClient(rpc),
		executions:  workspacev1connect.NewExecutionServiceClient(rpc),
		asOwner:     asOwner, workspaceID: items[0].GetId(),
		bin: buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(), pg: stack.DB.OpenSuperuser(t),
	}
	f.checkReenrollment(t, base)
	if status := enabled.stop(t); status != 0 {
		t.Fatalf("server shutdown: %d", status)
	}
}

// Without Redis, standalone memoh-oss still boots, keeps machine registrations
// and file capabilities, and neither advertises nor serves terminal operations.
func TestWorkspaceStandaloneWithoutRedis(t *testing.T) {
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
	credentials := workspacev1connect.NewMachineCredentialServiceClient(rpc)
	processes := workspacev1connect.NewProcessControlServiceClient(rpc)
	executions := workspacev1connect.NewExecutionServiceClient(rpc)
	start := standaloneWorkspaceServer(t, stack, origin, nil)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	bootstrapSrv := start("")
	tenant := registerPasswordUser(t, browser, "no-redis@example.com", selfHostInitialPassword, "Files Owner", "").GetActiveTenantId()
	if status := bootstrapSrv.stop(t); status != 0 {
		t.Fatalf("bootstrap server shutdown: %d", status)
	}
	server := start(tenant)
	asOwner := func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) }
	created, err := owner.RegisterMachine(asOwner(), &workspacev1.RegisterMachineRequest{Name: "files-only"})
	wsID := harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := credentials.IssueWorkspaceCredential(asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: wsID})
	f := &memohdFixture{
		workspaces: owner, credentials: credentials, processes: processes, executions: executions,
		asOwner: asOwner, workspaceID: wsID, credential: harness.Must(t, issued, err),
		bin: buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(), pg: stack.DB.OpenSuperuser(t),
	}
	project := t.TempDir()
	daemon := f.startAt(t, base, "--workdir", project, "--file-root", project)
	waitFor(t, "online file-only machine without terminal capabilities", func() bool {
		details, getErr := owner.GetWorkspace(asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: wsID})
		env := harness.Must(t, details, getErr).GetWorkspace().GetEnvironment()
		return env.GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE && env.GetFiles()
	})
	details, err := owner.GetWorkspace(asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: wsID})
	env := harness.Must(t, details, err).GetWorkspace().GetEnvironment()
	if env.GetProcess() || env.GetPty() || env.GetProcessInspection() || env.GetOutputHistory() || env.GetPtyViewers() {
		t.Fatalf("workspace without Redis advertised terminal capabilities: %+v", env)
	}
	execID := workspacepub.NewExecutionID().String()
	for name, callErr := range map[string]error{
		"SpawnProcess":   errOf(processes.SpawnProcess(asOwner(), &workspacev1.SpawnProcessRequest{WorkspaceId: wsID, Script: "echo nope"})),
		"GetProcess":     errOf(processes.GetProcess(asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: wsID, ExecutionId: execID})),
		"KillProcess":    errOf(processes.KillProcess(asOwner(), &workspacev1.KillProcessRequest{WorkspaceId: wsID, ExecutionId: execID})),
		"ReadOutput":     errOf(processes.ReadOutput(asOwner(), &workspacev1.ReadOutputRequest{WorkspaceId: wsID, ExecutionId: execID, MaxBytes: 64})),
		"SendInput":      errOf(processes.SendInput(asOwner(), &workspacev1.SendInputRequest{WorkspaceId: wsID, ExecutionId: execID, Data: []byte("x")})),
		"ListExecutions": errOf(executions.ListExecutions(asOwner(), &workspacev1.ListExecutionsRequest{WorkspaceId: wsID})),
		"GetExecution":   errOf(executions.GetExecution(asOwner(), &workspacev1.GetExecutionRequest{WorkspaceId: wsID, ExecutionId: execID})),
	} {
		t.Run(name, func(t *testing.T) {
			harness.AssertCode(t, callErr, connect.CodeFailedPrecondition, workspacepub.CodeProtocolUnsupported)
		})
	}
	if code := daemon.stop(t); code != 0 {
		t.Fatalf("daemon shutdown: %d", code)
	}
	if status := server.stop(t); status != 0 {
		t.Fatalf("server shutdown: %d", status)
	}
}

func errOf[T any](_ T, err error) error { return err }

func standaloneWorkspaceServer(t *testing.T, stack harness.Stack, origin *url.URL, redisCfg *redis.Config) func(string) *workspaceTestProcess {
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
		if redisCfg != nil {
			quotedAddrs := make([]string, len(redisCfg.Addrs))
			for i, addr := range redisCfg.Addrs {
				quotedAddrs[i] = strconv.Quote(addr)
			}
			mode := string(redisCfg.Mode)
			if mode == "" {
				mode = "standalone"
			}
			settings += fmt.Sprintf(
				"redis:\n  mode: %s\n  addrs: [%s]\n  db: %d\n  key_prefix: %s\n  tls_enabled: %t\n",
				strconv.Quote(mode),
				strings.Join(quotedAddrs, ", "),
				redisCfg.DB,
				strconv.Quote(redisCfg.KeyPrefix),
				redisCfg.TLSEnabled,
			)
			if redisCfg.Username != "" {
				settings += "  username: " + strconv.Quote(redisCfg.Username) + "\n"
			}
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
		if redisCfg != nil && !redisCfg.Password.IsEmpty() {
			cmd.Env = append(cmd.Env, "MEMOH_REDIS__PASSWORD="+redisCfg.Password.ExposeSecret())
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
		issued, err := f.credentials.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
		f.credential = harness.Must(t, issued, err)
		daemon := f.startAt(t, base, "--workdir", project, "--file-root", project)
		waitFor(t, "registered machine capabilities", func() bool {
			details, err := f.workspaces.GetWorkspace(f.asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
			env := harness.Must(t, details, err).GetWorkspace().GetEnvironment()
			return env.GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE &&
				env.GetProcess() && env.GetPty() && env.GetFiles()
		})
		return daemon
	}
	first := connectMachine()
	before := f.runToEnd(t, first, "echo first >> runs; exit 7")
	requireProcessExit(t, before, 7)
	revoked, err := f.credentials.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	if first.wait(t) != memohdExitNoPerm || f.startAt(t, base).wait(t) != memohdExitNoPerm {
		t.Fatal("revoked machine stayed connected or reconnected")
	}
	offline, err := f.workspaces.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	if items := harness.Must(t, offline, err).GetItems(); len(items) != 1 || items[0].GetId() != f.workspaceID || items[0].GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("revocation must leave the offline registration intact")
	}
	next := connectMachine()
	after := f.runToEnd(t, next, "echo second >> runs")
	original := f.waitForProcess(t, before.GetExecutionId())
	requireProcessExit(t, original, 7)
	requireProcessExit(t, after, 0)
	if after.GetExecutionId() == before.GetExecutionId() {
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
