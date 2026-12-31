package cliapp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	testTeamID  = "tnt_01j9bjq7rkf0tbgt3a5c7w2ncd"
	testPairEnv = "test"
)

type fakePairingServer struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler

	calls    atomic.Int32
	onRedeem func(*workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error)
}

func (f *fakePairingServer) RedeemConnectToken(_ context.Context, req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
	f.calls.Add(1)
	if f.onRedeem != nil {
		return f.onRedeem(req)
	}
	cred, _, _, err := crypto.GenerateStructuredToken("mc_wk_"+testPairEnv, 0)
	if err != nil {
		return nil, err
	}
	name := req.GetName()
	if name == "" {
		name = "enrolled-box"
	}
	return &workspacev1.RedeemConnectTokenResponse{
		WorkspaceId:     testWorkspace,
		WorkspaceName:   name,
		TenantId:        testTeamID,
		CredentialToken: cred,
	}, nil
}

func enrollmentToken(t *testing.T) string {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_enr_"+testPairEnv, 0)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func connectTestRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: private test fixture directory.
			t.Fatal(err)
		}
	}
	return dir
}

func TestConnectStateDirDisjointProtection(t *testing.T) {
	t.Run("disjointFromDirs checks containment, ancestry, and symlinks", func(t *testing.T) {
		root := connectTestRoot(t)
		stateDir := filepath.Join(root, "state")
		stateChild := filepath.Join(stateDir, "child")
		sibling := filepath.Join(root, "sibling")
		parent := filepath.Dir(stateDir)
		for _, dir := range []string{stateChild, sibling} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if !disjointFromDirs(stateDir, sibling) {
			t.Fatal("disjoint sibling directory was rejected")
		}
		for name, target := range map[string]string{
			"equal":  stateDir,
			"parent": parent,
			"child":  stateChild,
		} {
			if disjointFromDirs(stateDir, target) {
				t.Errorf("overlapping %s directory %q was accepted", name, target)
			}
		}
		if runtime.GOOS != "windows" {
			alias := filepath.Join(root, "alias-to-state")
			if err := os.Symlink(stateDir, alias); err != nil {
				t.Fatal(err)
			}
			if disjointFromDirs(stateDir, alias) {
				t.Fatal("symlink alias pointing to stateDir was accepted")
			}
			childAlias := filepath.Join(root, "alias-to-child")
			if err := os.Symlink(stateChild, childAlias); err != nil {
				t.Fatal(err)
			}
			if disjointFromDirs(stateDir, childAlias) {
				t.Fatal("symlink alias pointing inside stateDir was accepted")
			}
		}
	})
}

func enrollmentServer(t *testing.T, svc *fakePairingServer, dropReply bool) *httptest.Server {
	t.Helper()
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !dropReply {
			mux.ServeHTTP(w, r)
			return
		}
		// Let the exchange finish, then disconnect without returning any bytes.
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, r)
		if response.Code != http.StatusOK || response.Body.Len() == 0 {
			t.Error("expected a completed redemption before disconnect")
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testInstallation(t *testing.T) (*installation, string) {
	t.Helper()
	base := connectTestRoot(t)
	project, bin := filepath.Join(base, "project"), filepath.Join(base, "install", "bin")
	for _, dir := range []string{project, bin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	i, err := openInstallation(filepath.Join(bin, "memoh"+exeSuffix), filepath.Join(base, "service"))
	if err != nil {
		t.Fatal(err)
	}
	i.hosting = hostingOps{nonSystemd: false}
	i.confirm = func(context.Context, replacementSummary) error { return nonInteractiveConfirmationError() }
	i.inspectVault = func(context.Context) (vault.Inventory, error) { return vault.Inventory{}, nil }
	i.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	t.Cleanup(i.close)
	return i, project
}

func TestSetupKeepsBindingAcrossFailureAndRepair(t *testing.T) {
	for _, failure := range []string{"success", "manager", "store unavailable", "save", "lost reply", "refused", "registration", "startup"} {
		t.Run(failure, func(t *testing.T) {
			local, project := testInstallation(t)
			code, err := parseEnrollmentCode(enrollmentToken(t))
			if err != nil {
				t.Fatal(err)
			}
			machine := machineCredential(t)
			svc := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
				if req.GetName() != "laptop" || req.GetToken() != code.raw || req.GetOwnerScope() != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
					t.Error("unexpected registration request")
				}
				if failure == "refused" {
					return nil, connectrpc.NewError(connectrpc.CodeUnauthenticated, "invalid token")
				}
				// A server-supplied label cannot inject output or disclose either token.
				name := "laptop\nConnected"
				if failure == "save" {
					name = machine
				}
				if failure == "registration" {
					name = code.raw
				}
				return &workspacev1.RedeemConnectTokenResponse{
					WorkspaceId: testWorkspace, CredentialToken: machine, WorkspaceName: name,
				}, nil
			}}
			srv := enrollmentServer(t, svc, failure == "lost reply")
			p := pairing{scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT, server: srv.URL, connector: "https://connector.example", name: "laptop", workdir: project}
			expected, err := vault.NewTarget(p.connector, testWorkspace)
			if err != nil {
				t.Fatal(err)
			}
			local.check = func(context.Context) error {
				if failure == "store unavailable" {
					return vault.ErrUnavailable
				}
				return nil
			}
			saved := false
			local.save = func(target vault.Target, _ context.Context, token string) error {
				if target != expected || token != machine || saved {
					t.Fatal("wrong credential, duplicate write or incorrect destination")
				}
				if failure == "save" {
					return vault.ErrUnavailable
				}
				saved = true
				return nil
			}
			local.load = func(target vault.Target, _ context.Context) (string, error) {
				if !saved || target != expected {
					t.Fatal("wrong credential lookup")
				}
				return machine, nil
			}
			var calls int
			local.manage = func(cmd service.Command, _ context.Context, launcher string, output io.Writer) error {
				calls++
				_, _ = io.WriteString(output, "platform-specific diagnostics\n")
				server, id, dir := cmd.Pairing()
				if launcher != local.launcher || (server != "" && (server != p.connector || dir != project)) {
					t.Fatal("registration did not preserve project or installation")
				}
				if calls == 2 && (id != testWorkspace || !saved) {
					t.Fatal("service started before saving the binding")
				}
				if calls == 1 && failure == "manager" || calls == 2 && failure == "registration" || calls == 3 && failure == "startup" {
					return errors.New("manager failed")
				}
				if calls == 2 {
					confirm := setupConfirmation(config{stateDir: filepath.Join(local.root.Name(), id), workspaceID: id, server: server})
					if confirm == nil {
						t.Fatal("missing setup confirmation request")
					}
					confirm()
				}
				return nil
			}
			var out bytes.Buffer
			input := credentialPipe(t, code.raw+"\n")
			err = local.setup(t.Context(), p, input, &out, &out)
			if (err == nil) != (failure == "success") {
				t.Fatalf("unexpected setup outcome: %v", err)
			}
			if strings.Contains(out.String(), machine) || strings.Contains(out.String(), code.raw) || strings.Contains(out.String(), "Connected") {
				t.Fatal("unsafe or unconfirmed output")
			}
			checkSetupProgress(t, failure, out.String(), err)
			if failure == "manager" || failure == "store unavailable" {
				unread, readErr := io.ReadAll(input)
				if readErr != nil || string(unread) != code.raw+"\n" || svc.calls.Load() != 0 || saved {
					t.Fatal("preflight consumed the code")
				}
				return
			}
			if svc.calls.Load() != 1 {
				t.Fatal("unexpected redemption count")
			}
			record, exists, readErr := local.read()
			if readErr != nil {
				t.Fatal(readErr)
			}
			if failure == "refused" {
				if exists || saved || calls != 1 {
					t.Fatal("refused token created a registration")
				}
				return
			}
			if !exists || record.Workdir != project {
				t.Fatal("registration missing after exchange")
			}
			if failure == "lost reply" || failure == "save" {
				if saved || calls != 1 {
					t.Fatal("started without a credential")
				}
				if failure == "lost reply" && local.setup(t.Context(), p, nil, &out, &out) == nil {
					t.Fatal("accepted uncertain exchange")
				}
			} else {
				if err = local.resume(t.Context(), "register", "", &out); err != nil {
					t.Fatal(err)
				}
				out.Reset()
				if err = local.setup(t.Context(), p, nil, &out, &out); clikit.ExitCode(err) != clikit.ExitConfig {
					t.Fatalf("repeat setup without interactive confirmation = %v, want config error", err)
				}
				p.connector = "https://other.example"
				err = local.setup(t.Context(), p, nil, &out, &out)
				if clikit.ExitCode(err) != clikit.ExitConfig {
					t.Fatalf("switching servers without interactive confirmation = %v, want config error", err)
				}
			}
			if svc.calls.Load() != 1 {
				t.Fatal("replayed enrollment")
			}
			data, err := local.root.ReadFile(registrationFile)
			if err != nil || bytes.Contains(data, []byte(machine)) || bytes.Contains(data, []byte(code.raw)) {
				t.Fatal("secret in registration")
			}
		})
	}
}

func TestSetupIgnoresStaleReceipt(t *testing.T) {
	local, project := testInstallation(t)
	machine := machineCredential(t)
	svc := &fakePairingServer{onRedeem: func(*workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
		return &workspacev1.RedeemConnectTokenResponse{
			WorkspaceId: testWorkspace, WorkspaceName: "Studio Mac", CredentialToken: machine,
		}, nil
	}}
	server := enrollmentServer(t, svc, false).URL
	p := pairing{server: server, connector: server, workdir: project, name: "Requested name", scope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER}
	if err := local.root.MkdirAll(filepath.Join(setupNotice(server, testWorkspace), "online"), 0o700); err != nil {
		t.Fatal(err)
	}
	local.check = func(context.Context) error { return nil }
	var saved string
	local.save = func(_ vault.Target, _ context.Context, token string) error { saved = token; return nil }
	local.load = func(vault.Target, context.Context) (string, error) { return saved, nil }
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	var out, diag bytes.Buffer
	if err := local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), &out, &diag); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"Installation complete", "◌ Connecting", "Studio Mac", "Personal"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in the installation summary", want)
		}
	}
	if strings.Contains(text, "File tools") {
		t.Fatalf("unexpected file tools toggle in setup summary: %q", text)
	}
	if !strings.Contains(text, "│  ◌ Connecting                      Studio Mac  │") || strings.Contains(text, "● Online") ||
		strings.Contains(text, "Requested name") || !strings.HasSuffix(text, "╯\n") {
		t.Fatal("expected a pending connection and the registered name in the card header")
	}
	if strings.Contains(text, testWorkspace) || saved != machine || strings.Contains(text+diag.String(), machine) || svc.calls.Load() != 1 {
		t.Fatal("expected one registration without exposing credentials or falling back to the workspace ID")
	}
}

func checkSetupProgress(t *testing.T, failure, text string, err error) {
	t.Helper()
	if !strings.Contains(text, "Active team members can run commands as") || !strings.Contains(text, "not sandboxed") ||
		strings.Contains(text, "platform-specific diagnostics") {
		t.Fatal("expected the access warning without service manager output")
	}
	for _, label := range []string{"Installation complete", "● Online", testWorkspace, "Access        Team", "Auto-start    Enabled"} {
		if strings.Contains(text, label) != (failure == "success") {
			t.Fatalf("unexpected %q for %s: %s", label, failure, text)
		}
	}
	if strings.Contains(text, "close this terminal") || strings.Contains(text, "Settings >") {
		t.Fatal("unexpected setup footer")
	}
	if err == nil {
		return
	}
	var diag bytes.Buffer
	commandFailure(&diag, "memoh setup", err)
	want := map[string]string{
		"manager": "code was not used", "store unavailable": "code was not used",
		"refused": "Generate a new code in Settings > Workspaces > Connect workspace", "lost reply": "Do not repeat",
		"save": "revoke", "registration": "daemon register", "startup": "daemon status",
	}
	if !strings.Contains(diag.String(), want[failure]) || strings.Contains(diag.String(), "mc_enr_") || strings.Contains(diag.String(), "mc_wk_") {
		t.Fatal("missing or unsafe recovery instructions")
	}
}

func TestSetupBoundaries(t *testing.T) {
	i, project := testInstallation(t)
	if another, err := openInstallation(i.launcher, i.root.Name()); err == nil {
		another.close()
		t.Fatal("concurrent setup acquired the installation")
	}
	for _, dir := range []string{i.root.Name(), filepath.Dir(i.root.Name()), filepath.Dir(i.launcher), filepath.Join(project, "missing")} {
		if _, err := i.prepare(registration{Connector: "https://example.org", Workdir: dir}); err == nil {
			t.Fatalf("accepted project %s", dir)
		}
	}
	cmd, err := i.prepare(registration{Connector: "https://example.org", Workdir: project})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, root := cmd.Pairing(); root != project {
		t.Fatalf("prepare paired root %q, want %q", root, project)
	}
	if _, legacyErr := i.prepare(registration{Connector: "https://example.org", Workdir: project, legacyNoFilesDisabled: true}); clikit.ExitCode(legacyErr) != clikit.ExitConfig {
		t.Fatalf("prepare accepted legacy no_files registration: %v", legacyErr)
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(project, "alias")
		if err = os.Symlink(i.root.Name(), alias); err != nil {
			t.Fatal(err)
		}
		if bad, e := openInstallation(i.launcher, alias); e == nil {
			bad.close()
			t.Fatal("accepted symlink registration directory")
		}
	}
}

func TestProjectChangeRequiresExplicitRepairAndReusesIdentity(t *testing.T) {
	local, first := testInstallation(t)
	second := connectTestRoot(t)
	r := registration{Server: "https://api.example", Connector: "https://link.example", Workspace: testWorkspace, Workdir: first}
	if err := local.write(r); err != nil {
		t.Fatal(err)
	}
	expected, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	local.save = func(vault.Target, context.Context, string) error { t.Fatal("changed credential"); return nil }
	local.load = func(target vault.Target, _ context.Context) (string, error) {
		if target != expected {
			t.Fatal("wrong workspace or connector")
		}
		return machineCredential(t), nil
	}
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return errors.New("service exists") }
	if local.resume(ctx, registerCommand, second, io.Discard) == nil {
		t.Fatal("replaced an active service")
	}
	if got, _, e := local.read(); e != nil || got != r {
		t.Fatal("changed registration after failure")
	}
	if local.setup(ctx, pairing{server: r.Server, connector: r.Connector, workdir: second}, nil, io.Discard, io.Discard) == nil {
		t.Fatal("setup changed the project")
	}
	var activated bool
	local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		server, id, root := cmd.Pairing()
		if id != "" {
			activated = true
			if server != r.Connector || id != testWorkspace || root != second {
				t.Fatal("wrong service binding")
			}
		}
		return nil
	}
	if err = local.resume(ctx, registerCommand, second, io.Discard); err != nil || !activated {
		t.Fatal("repair did not activate the new project", err)
	}
	r.Workdir = second
	if got, _, e := local.read(); e != nil || got != r {
		t.Fatal("lost registration during project change")
	}
	if local.unpair(ctx, pairing{connector: "https://other.example", workspace: r.Workspace}) == nil {
		t.Fatal("removed a different pairing")
	}
}

func setTestHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
}

func openHomeInstallation(t *testing.T, home string) (*installation, string, string) {
	t.Helper()
	bin := filepath.Join(home, ".local", "bin")
	serviceDir := filepath.Join(home, ".config", "memohd", "service")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	local, err := openInstallation(filepath.Join(bin, "memoh"+exeSuffix), serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	local.hosting = hostingOps{nonSystemd: false}
	local.confirm = func(context.Context, replacementSummary) error { return nonInteractiveConfirmationError() }
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	if !usesCredentialFile() {
		local.inspectVault = func(context.Context) (vault.Inventory, error) { return vault.Inventory{}, nil }
	}
	t.Cleanup(local.close)
	return local, serviceDir, bin
}

func TestSetupAllowsHomeDirectoryWorkflow(t *testing.T) {
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	otherProject := filepath.Join(base, "project")
	noteDir := filepath.Join(home, "notes")
	notePath := filepath.Join(noteDir, "readme.txt")
	for _, dir := range []string{noteDir, otherProject} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(notePath, []byte("keep-home-data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	local, serviceDir, bin := openHomeInstallation(t, home)
	t.Chdir(home)

	for _, bad := range []string{base, serviceDir, bin} {
		if _, err := local.prepare(registration{Connector: "https://connector.example", Workdir: bad}); err == nil {
			t.Fatalf("prepare accepted unsafe directory %q", bad)
		}
	}

	code, err := parseEnrollmentCode(enrollmentToken(t))
	if err != nil {
		t.Fatal(err)
	}
	machine := machineCredential(t)
	svc := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
		if req.GetToken() != code.raw {
			t.Error("unexpected enrollment token")
		}
		return &workspacev1.RedeemConnectTokenResponse{
			WorkspaceId:     testWorkspace,
			WorkspaceName:   "Home Mac",
			CredentialToken: machine,
		}, nil
	}}
	srv := enrollmentServer(t, svc, false)
	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    srv.URL,
		connector: "https://connector.example",
		name:      "Home Mac",
	}
	expected, err := vault.NewTarget(p.connector, testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	local.check = func(context.Context) error { return nil }
	saved := false
	forbidSave := false
	local.save = func(target vault.Target, _ context.Context, token string) error {
		if forbidSave || saved || target != expected || token != machine {
			t.Fatal("unexpected credential write during home workflow")
		}
		saved = true
		return nil
	}
	local.load = func(target vault.Target, _ context.Context) (string, error) {
		if !saved || target != expected {
			t.Fatal("unexpected credential lookup")
		}
		return machine, nil
	}
	calls := 0
	failStartup := true
	var lastRoot string
	local.manage = func(cmd service.Command, _ context.Context, launcher string, _ io.Writer) error {
		calls++
		server, id, root := cmd.Pairing()
		if launcher != local.launcher {
			t.Fatal("launcher mismatch")
		}
		if server != "" {
			if server != p.connector {
				t.Fatalf("unexpected connector %q", server)
			}
			lastRoot = root
		}
		if calls == 2 && id == testWorkspace {
			confirm := setupConfirmation(config{stateDir: filepath.Join(local.root.Name(), id), workspaceID: id, server: server})
			if confirm == nil {
				t.Fatal("missing setup confirmation")
			}
			confirm()
		}
		if failStartup && calls == 3 {
			return errors.New("service startup failed")
		}
		return nil
	}

	var out bytes.Buffer
	if setupErr := local.setup(t.Context(), p, credentialPipe(t, code.raw+"\n"), &out, &out); setupErr == nil {
		t.Fatal("expected initial service startup failure to surface")
	}
	if !saved || svc.calls.Load() != 1 || lastRoot != home {
		t.Fatalf("unexpected state after startup failure: saved=%t calls=%d root=%q", saved, svc.calls.Load(), lastRoot)
	}
	record, exists, readErr := local.read()
	if readErr != nil || !exists || record.Workdir != home || record.Workspace != testWorkspace || record.legacyNoFilesDisabled {
		t.Fatalf("registration lost after startup failure: %+v exists=%t err=%v", record, exists, readErr)
	}
	rawReg, rawErr := local.root.ReadFile(registrationFile)
	if rawErr != nil || bytes.Contains(rawReg, []byte("no_files")) || bytes.Contains(rawReg, []byte("files_enabled")) {
		t.Fatalf("new registration serialized unexpected file toggle: err=%v body=%q", rawErr, rawReg)
	}

	failStartup = false
	for _, action := range []string{registerCommand, "start", "restart"} {
		out.Reset()
		if resumeErr := local.resume(t.Context(), action, "", &out); resumeErr != nil {
			t.Fatalf("resume(%s) failed for home: %v", action, resumeErr)
		}
		if lastRoot != home {
			t.Fatalf("resume(%s) paired file root %q, want %q", action, lastRoot, home)
		}
	}

	out.Reset()
	if repeatErr := local.setup(t.Context(), p, nil, &out, &out); clikit.ExitCode(repeatErr) != clikit.ExitConfig {
		t.Fatalf("repeat setup without interactive confirmation = %v, want config error", repeatErr)
	}
	if svc.calls.Load() != 1 {
		t.Fatalf("repeat setup replayed exchange (calls=%d)", svc.calls.Load())
	}

	switches := map[string]pairing{
		"server":    {scope: p.scope, server: "https://other.example", connector: p.connector, name: p.name},
		"connector": {scope: p.scope, server: p.server, connector: "https://other.example", name: p.name},
		"project":   {scope: p.scope, server: p.server, connector: p.connector, name: p.name, workdir: otherProject},
	}
	for name, changed := range switches {
		if switchErr := local.setup(t.Context(), changed, nil, io.Discard, io.Discard); switchErr == nil {
			t.Fatalf("setup implicitly switched %s", name)
		}
	}
	if got, ok, checkErr := local.read(); checkErr != nil || !ok || got != record || svc.calls.Load() != 1 {
		t.Fatalf("registration changed after rejected switches: %+v ok=%t err=%v calls=%d", got, ok, checkErr, svc.calls.Load())
	}

	forbidSave = true
	if moveErr := local.resume(t.Context(), registerCommand, otherProject, io.Discard); moveErr != nil {
		t.Fatalf("re-register to regular project failed: %v", moveErr)
	}
	if got, ok, checkErr := local.read(); checkErr != nil || !ok || got.Workdir != otherProject || got.Workspace != testWorkspace || lastRoot != otherProject {
		t.Fatalf("unexpected registration after switching to regular project: %+v ok=%t err=%v root=%q", got, ok, checkErr, lastRoot)
	}
	if backErr := local.resume(t.Context(), registerCommand, home, io.Discard); backErr != nil {
		t.Fatalf("re-register back to home failed: %v", backErr)
	}
	if got, ok, checkErr := local.read(); checkErr != nil || !ok || got.Workdir != home || got.Workspace != testWorkspace || lastRoot != home {
		t.Fatalf("unexpected registration after switching back to home: %+v ok=%t err=%v root=%q", got, ok, checkErr, lastRoot)
	}

	explicitHome := filepath.Join(base, "explicit-home")
	if mkErr := os.MkdirAll(explicitHome, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	localExplicit, _, _ := openHomeInstallation(t, explicitHome)
	explicitCode, parseErr := parseEnrollmentCode(enrollmentToken(t))
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	explicitSvc := &fakePairingServer{}
	explicitSrv := enrollmentServer(t, explicitSvc, false)
	explicitPairing := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    explicitSrv.URL,
		connector: "https://connector.example",
		name:      "Explicit Home",
		workdir:   explicitHome,
	}
	explicitSaved := false
	explicitRoot := ""
	localExplicit.check = func(context.Context) error { return nil }
	localExplicit.save = func(_ vault.Target, _ context.Context, _ string) error { explicitSaved = true; return nil }
	localExplicit.load = func(vault.Target, context.Context) (string, error) { return machine, nil }
	localExplicit.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		server, id, root := cmd.Pairing()
		if server != "" {
			explicitRoot = root
		}
		if id == testWorkspace {
			if confirm := setupConfirmation(config{stateDir: filepath.Join(localExplicit.root.Name(), id), workspaceID: id, server: server}); confirm != nil {
				confirm()
			}
		}
		return nil
	}
	if expErr := localExplicit.setup(t.Context(), explicitPairing, credentialPipe(t, explicitCode.raw+"\n"), io.Discard, io.Discard); expErr != nil {
		t.Fatalf("explicit --workdir home setup failed: %v", expErr)
	}
	expRec, expOK, expReadErr := localExplicit.read()
	if expReadErr != nil || !expOK || !explicitSaved || expRec.Workdir != explicitHome || explicitRoot != explicitHome || explicitSvc.calls.Load() != 1 {
		t.Fatalf("unexpected explicit home setup result: %+v ok=%t saved=%t root=%q calls=%d err=%v", expRec, expOK, explicitSaved, explicitRoot, explicitSvc.calls.Load(), expReadErr)
	}

	noteData, noteErr := os.ReadFile(notePath)
	if noteErr != nil || string(noteData) != "keep-home-data\n" {
		t.Fatalf("pre-existing home file changed: %q %v", noteData, noteErr)
	}
	noteInfo, infoErr := os.Stat(notePath)
	if infoErr != nil {
		t.Fatal(infoErr)
	}
	if runtime.GOOS != "windows" && noteInfo.Mode().Perm() != 0o600 {
		t.Fatalf("pre-existing home file mode = %o, want 0600", noteInfo.Mode().Perm())
	}
	entries, listErr := os.ReadDir(noteDir)
	if listErr != nil || len(entries) != 1 || entries[0].Name() != "readme.txt" {
		t.Fatalf("pre-existing home directory structure changed: %v %v", entries, listErr)
	}
}

func assertNoSecretOrKeychainText(t *testing.T, text string, secrets ...string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, banned := range []string{"keychain", "unlock", "mc_enr_", "mc_wk_"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("output contained forbidden text %q: %q", banned, text)
		}
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("output leaked secret value: %q", text)
		}
	}
}

func TestMissingAndDamagedCredentialRecovery(t *testing.T) {
	if !usesCredentialFile() {
		return
	}
	const otherWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	otherProject := filepath.Join(base, "other-project")
	if err := os.MkdirAll(otherProject, 0o700); err != nil {
		t.Fatal(err)
	}
	local, serviceDir, _ := openHomeInstallation(t, home)
	ctx := t.Context()

	svc := &fakePairingServer{}
	srv := enrollmentServer(t, svc, false)
	r := registration{
		Server:    srv.URL,
		Connector: "https://link.example",
		Workspace: testWorkspace,
		Workdir:   home,
	}
	if err := local.write(r); err != nil {
		t.Fatal(err)
	}

	rawCode := enrollmentToken(t)
	input := credentialPipe(t, rawCode+"\n")
	manageCalls := 0
	serviceExists := false
	local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		manageCalls++
		_, id, _ := cmd.Pairing()
		if id != "" {
			t.Fatalf("service start/register ran despite invalid credential: %+v", cmd)
		}
		if serviceExists {
			return errors.New("service exists")
		}
		return nil
	}

	// 1. Missing credential file blocks repeat setup, register, rebind, start, and restart.
	var out bytes.Buffer
	setupErr := local.setup(ctx, pairing{server: r.Server, connector: r.Connector}, input, &out, &out)
	if clikit.ExitCode(setupErr) != clikit.ExitConfig {
		t.Fatalf("repeat setup with missing file = %v, want config error", setupErr)
	}
	hint := hintOf(setupErr)
	unread, readErr := io.ReadAll(input)
	if readErr != nil || string(unread) != rawCode+"\n" || svc.calls.Load() != 0 {
		t.Fatalf("repeat setup consumed or redeemed code: readErr=%v calls=%d", readErr, svc.calls.Load())
	}
	assertNoSecretOrKeychainText(t, out.String()+setupErr.Error()+hint, rawCode)

	for _, args := range [][]string{
		{registerCommand},
		{registerCommand, "--workdir", otherProject},
		{"start"},
		{"restart"},
	} {
		var stderr bytes.Buffer
		code := local.resumeInstallation(ctx, args, &out, &stderr)
		if code != clikit.ExitConfig {
			t.Fatalf("resumeInstallation(%v) = (code=%d stderr=%q), want ExitConfig", args, code, stderr.String())
		}
		for _, want := range []string{
			"memoh daemon register",
			"daemon unregister",
			"unpair --server '" + r.Connector + "' --workspace " + r.Workspace,
		} {
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("resumeInstallation(%v) missing recovery guidance %q in stderr %q", args, want, stderr.String())
			}
		}
		assertNoSecretOrKeychainText(t, stderr.String(), rawCode)
	}
	if got, ok, err := local.read(); err != nil || !ok || got != r {
		t.Fatalf("missing credential modified registration: %+v ok=%t err=%v", got, ok, err)
	}
	if manageCalls != 0 {
		t.Fatalf("missing credential reached service manager (%d calls)", manageCalls)
	}
	if _, statErr := os.Lstat(filepath.Join(serviceDir, selfupdate.InstallationFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing credential wrote installation metadata: %v", statErr)
	}

	_, savedErr := loadSavedCredential(ctx, r.Connector, r.Workspace, home)
	if clikit.ExitCode(savedErr) != clikit.ExitConfig || hintOf(savedErr) == "" {
		t.Fatalf("loadSavedCredential missing error = (%v, hint=%q), want config error with hint", savedErr, hintOf(savedErr))
	}
	assertNoSecretOrKeychainText(t, savedErr.Error()+hintOf(savedErr), rawCode)

	// 2. Corrupted and world-readable credential files preserve both file and registration.
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	machine := machineCredential(t)
	if err = target.Store(ctx, machine); err != nil {
		t.Fatal(err)
	}
	credDir, err := vault.FileDirectory()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(credDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 credential file in %q, got %v %v", credDir, entries, err)
	}
	credName := entries[0].Name()
	credFile := filepath.Join(credDir, credName)
	credRoot, err := os.OpenRoot(credDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = credRoot.Close() }()
	validBytes, err := credRoot.ReadFile(credName)
	if err != nil {
		t.Fatal(err)
	}

	if err = credRoot.WriteFile(credName, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptErr := local.resume(ctx, registerCommand, "", &out)
	if clikit.ExitCode(corruptErr) != clikit.ExitConfig || hintOf(corruptErr) == "" {
		t.Fatalf("corrupted credential error = (%v, hint=%q), want config error with hint", corruptErr, hintOf(corruptErr))
	}
	assertNoSecretOrKeychainText(t, corruptErr.Error()+hintOf(corruptErr), machine, rawCode)
	if _, savedErr = loadSavedCredential(ctx, r.Connector, r.Workspace, home); clikit.ExitCode(savedErr) != clikit.ExitConfig {
		t.Fatalf("loadSavedCredential corrupted error = %v, want config error", savedErr)
	}
	if unpairErr := local.unpair(ctx, pairing{connector: r.Connector, workspace: r.Workspace}); unpairErr == nil {
		t.Fatal("unpair removed corrupted credential file")
	}
	if data, readFileErr := os.ReadFile(credFile); readFileErr != nil || string(data) != "corrupted" {
		t.Fatalf("corrupted file was modified: %q %v", data, readFileErr)
	}
	if got, ok, readRegErr := local.read(); readRegErr != nil || !ok || got != r {
		t.Fatalf("corrupted file altered registration: %+v ok=%t err=%v", got, ok, readRegErr)
	}

	if err = credRoot.WriteFile(credName, validBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(credFile, 0o644); err != nil { //nolint:gosec // G302: simulate unsafe credential file mode in temp fixture.
		t.Fatal(err)
	}
	permErr := local.resume(ctx, registerCommand, "", &out)
	if clikit.ExitCode(permErr) != clikit.ExitConfig || hintOf(permErr) == "" {
		t.Fatalf("bad-permission credential error = (%v, hint=%q), want config error with hint", permErr, hintOf(permErr))
	}
	assertNoSecretOrKeychainText(t, permErr.Error()+hintOf(permErr), machine, rawCode)
	if unpairErr := local.unpair(ctx, pairing{connector: r.Connector, workspace: r.Workspace}); unpairErr == nil {
		t.Fatal("unpair removed credential file with unsafe permissions")
	}

	// 3. Restoring valid permissions and contents allows register to reuse the original identity.
	if err = os.Chmod(credFile, 0o600); err != nil {
		t.Fatal(err)
	}
	activated := false
	local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		server, id, _ := cmd.Pairing()
		if id != "" {
			if server != r.Connector || id != r.Workspace {
				t.Fatalf("unexpected service identity: server=%q id=%q", server, id)
			}
			activated = true
		}
		return nil
	}
	out.Reset()
	if err = local.resume(ctx, registerCommand, "", &out); err != nil || !activated {
		t.Fatalf("resume after restoring credential failed: activated=%t err=%v", activated, err)
	}
	assertNoSecretOrKeychainText(t, out.String(), machine, rawCode)

	// 4. Unpair refuses mismatches or active services, and removes only the missing target's registration.
	otherTarget, err := vault.NewTarget(r.Connector, otherWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	otherMachine := machineCredential(t)
	if err = otherTarget.Store(ctx, otherMachine); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(credFile); err != nil {
		t.Fatal(err)
	}
	if err = local.unpair(ctx, pairing{connector: r.Connector, workspace: otherWorkspace}); err == nil {
		t.Fatal("unpair accepted mismatched workspace")
	}
	if err = local.unpair(ctx, pairing{connector: "https://other.example", workspace: r.Workspace}); err == nil {
		t.Fatal("unpair accepted mismatched connector")
	}
	serviceExists = true
	local.manage = func(service.Command, context.Context, string, io.Writer) error {
		return errors.New("service exists")
	}
	if err = local.unpair(ctx, pairing{connector: r.Connector, workspace: r.Workspace}); err == nil {
		t.Fatal("unpair removed registration while service still existed")
	}
	serviceExists = false
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	if err = local.unpair(ctx, pairing{connector: r.Connector, workspace: r.Workspace}); err != nil {
		t.Fatalf("unpair with absent service and missing credential failed: %v", err)
	}
	if _, ok, postUnpairErr := local.read(); postUnpairErr != nil || ok {
		t.Fatalf("registration still present after unpair: ok=%t err=%v", ok, postUnpairErr)
	}
	gotOther, err := otherTarget.Load(ctx)
	if err != nil || gotOther != otherMachine {
		t.Fatalf("unpair affected another target credential: err=%v match=%t", err, gotOther == otherMachine)
	}
}

func TestSetupRejectsPrivateDirOverlapBeforeRedeem(t *testing.T) {
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	cfgDir := filepath.Join(home, ".config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	local, _ := testInstallation(t)
	svc := &fakePairingServer{}
	srv := enrollmentServer(t, svc, false)
	saveCalls := 0
	manageCalls := 0
	local.check = func(context.Context) error { return errors.New("unexpected credential probe") }
	local.save = func(vault.Target, context.Context, string) error {
		saveCalls++
		return errors.New("unexpected credential write")
	}
	local.load = func(vault.Target, context.Context) (string, error) {
		return "", errors.New("unexpected credential read")
	}
	local.manage = func(service.Command, context.Context, string, io.Writer) error {
		manageCalls++
		return errors.New("unexpected service call")
	}

	rawCode := enrollmentToken(t)
	input := credentialPipe(t, rawCode+"\n")
	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    srv.URL,
		connector: "https://connector.example",
		name:      "Config Dir Box",
		workdir:   cfgDir,
	}
	setupErr := local.setup(t.Context(), p, input, io.Discard, io.Discard)
	if clikit.ExitCode(setupErr) != clikit.ExitConfig {
		t.Fatalf("setup(.config with files) = %v, want config error", setupErr)
	}
	assertNoSecretOrKeychainText(t, setupErr.Error()+hintOf(setupErr), rawCode)
	unread, readErr := io.ReadAll(input)
	if readErr != nil || string(unread) != rawCode+"\n" || svc.calls.Load() != 0 || saveCalls != 0 || manageCalls != 0 {
		t.Fatalf("private dir overlap had side effects: readErr=%v calls=%d save=%d manage=%d", readErr, svc.calls.Load(), saveCalls, manageCalls)
	}
	if _, exists, regErr := local.read(); regErr != nil || exists {
		t.Fatalf("rejected setup wrote registration: exists=%t err=%v", exists, regErr)
	}

	if _, cfgErr := local.prepare(registration{Connector: p.connector, Workdir: cfgDir}); clikit.ExitCode(cfgErr) != clikit.ExitConfig {
		t.Fatalf("prepare(.config) = %v, want config error", cfgErr)
	}
	homeCmd, homeErr := local.prepare(registration{Connector: p.connector, Workdir: home})
	if homeErr != nil {
		t.Fatalf("prepare(home) failed with private dirs under HOME: %v", homeErr)
	}
	if _, _, root := homeCmd.Pairing(); root != home {
		t.Fatalf("prepare(home) file root = %q, want %q", root, home)
	}
}

func TestRegistrationJSONSchemaAndStrictLegacyDecode(t *testing.T) {
	local, project := testInstallation(t)
	otherProject := connectTestRoot(t)
	ctx := t.Context()

	r := registration{
		Server:    "https://api.example",
		Connector: "https://connector.example",
		Workspace: testWorkspace,
		Workdir:   project,
	}
	if err := local.write(r); err != nil {
		t.Fatal(err)
	}
	raw, err := local.root.ReadFile(registrationFile)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 {
		t.Fatalf("expected exactly 4 registration fields, got %v", fields)
	}
	for _, key := range []string{"server", "connector", "workspace_id", "workdir"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing expected key %q in %s", key, raw)
		}
	}
	for _, forbidden := range []string{"no_files", "files_enabled"} {
		if _, ok := fields[forbidden]; ok {
			t.Fatalf("unexpected key %q serialized in %s", forbidden, raw)
		}
	}

	// Read-only lock-free helper must succeed while local still holds the exclusive lock.
	gotSaved, exists, savedErr := readSavedRegistration(local.root.Name())
	if savedErr != nil || !exists || gotSaved != r {
		t.Fatalf("readSavedRegistration while locked = (%+v, %t, %v), want %+v", gotSaved, exists, savedErr, r)
	}
	missingDir := filepath.Join(filepath.Dir(local.root.Name()), "missing-service")
	if _, missExists, missErr := readSavedRegistration(missingDir); missErr != nil || missExists {
		t.Fatalf("readSavedRegistration(missing) = (exists=%t err=%v), want (false, nil)", missExists, missErr)
	}
	if _, statErr := os.Lstat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("readSavedRegistration created missing directory: %v", statErr)
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(project, "service-alias")
		if linkErr := os.Symlink(local.root.Name(), alias); linkErr != nil {
			t.Fatal(linkErr)
		}
		if _, _, aliasErr := readSavedRegistration(alias); clikit.ExitCode(aliasErr) != clikit.ExitConfig {
			t.Fatalf("readSavedRegistration accepted symlink dir: %v", aliasErr)
		}
	}

	// Strict decoding must reject null, non-boolean, duplicate, and unknown fields.
	for name, body := range map[string]string{
		"null no_files":        `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":null}`,
		"string no_files":      `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":"true"}`,
		"number no_files":      `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":1}`,
		"object no_files":      `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":{}}`,
		"array no_files":       `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":[]}`,
		"duplicate no_files":   `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":false,"no_files":true}`,
		"unknown field":        `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"files_enabled":true}`,
		"case mismatch toggle": `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"NO_FILES":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			if writeErr := store.WriteAtomicPrivate(local.root, registrationFile, []byte(body)); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, _, readErr := local.read(); clikit.ExitCode(readErr) != clikit.ExitConfig {
				t.Fatalf("read() accepted invalid registration %s: %v", name, readErr)
			}
		})
	}

	// Legacy no_files: false and omitted no_files both remain compatible and rewrite clean on update.
	machine := machineCredential(t)
	local.load = func(vault.Target, context.Context) (string, error) { return machine, nil }
	var lastRoot string
	local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		if server, _, root := cmd.Pairing(); server != "" {
			lastRoot = root
		}
		return nil
	}
	for name, body := range map[string]string{
		"legacy false": `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":false}`,
		"missing key":  `{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			if writeErr := store.WriteAtomicPrivate(local.root, registrationFile, []byte(body)); writeErr != nil {
				t.Fatal(writeErr)
			}
			got, ok, readErr := local.read()
			if readErr != nil || !ok || got.legacyNoFilesDisabled {
				t.Fatalf("read(%s) = (%+v, %t, %v), want active compatible registration", name, got, ok, readErr)
			}
			var out bytes.Buffer
			if setupErr := local.setup(ctx, pairing{server: r.Server, connector: r.Connector}, nil, &out, &out); clikit.ExitCode(setupErr) != clikit.ExitConfig {
				t.Fatalf("setup without confirmation(%s) = %v, want config error", name, setupErr)
			}
			for _, action := range []string{registerCommand, "start", "restart"} {
				out.Reset()
				if resumeErr := local.resume(ctx, action, "", &out); resumeErr != nil || lastRoot != project {
					t.Fatalf("resume(%s, %s) = (err=%v root=%q)", name, action, resumeErr, lastRoot)
				}
				if strings.Contains(out.String(), "File tools") {
					t.Fatalf("normal details output still showed File tools toggle: %q", out.String())
				}
			}
			if moveErr := local.resume(ctx, registerCommand, otherProject, io.Discard); moveErr != nil || lastRoot != otherProject {
				t.Fatalf("workdir move(%s) = (err=%v root=%q)", name, moveErr, lastRoot)
			}
			updatedRaw, rawReadErr := local.root.ReadFile(registrationFile)
			if rawReadErr != nil || bytes.Contains(updatedRaw, []byte("no_files")) {
				t.Fatalf("updated registration still contained no_files: err=%v body=%q", rawReadErr, updatedRaw)
			}
		})
	}

	// Regular write() must never wash a legacy disabled registration.
	legacy := r
	legacy.legacyNoFilesDisabled = true
	if writeErr := local.write(legacy); clikit.ExitCode(writeErr) != clikit.ExitConfig {
		t.Fatalf("write() allowed washing legacy no_files registration: %v", writeErr)
	}
}

func jsonQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLegacyNoFilesRegistrationRefusedAcrossActivationPathsAndAllowsSafeExit(t *testing.T) {
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	otherProject := filepath.Join(base, "other-project")
	for _, dir := range []string{home, project, otherProject} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	local, serviceDir, _ := openHomeInstallation(t, home)
	ctx := t.Context()

	svc := &fakePairingServer{}
	srv := enrollmentServer(t, svc, false)
	const connector = "https://connector.example"

	var credFile string
	var origCred []byte
	machine := machineCredential(t)
	if usesCredentialFile() {
		target, targetErr := vault.NewTarget(connector, testWorkspace)
		if targetErr != nil {
			t.Fatal(targetErr)
		}
		if storeErr := target.Store(ctx, machine); storeErr != nil {
			t.Fatal(storeErr)
		}
		credDir, dirErr := vault.FileDirectory()
		if dirErr != nil {
			t.Fatal(dirErr)
		}
		entries, listErr := os.ReadDir(credDir)
		if listErr != nil || len(entries) != 1 {
			t.Fatalf("expected 1 credential file in %q, got %v %v", credDir, entries, listErr)
		}
		credFile = filepath.Join(credDir, entries[0].Name())
		var readCredErr error
		origCred, readCredErr = os.ReadFile(credFile)
		if readCredErr != nil {
			t.Fatal(readCredErr)
		}
	}

	legacyJSON := []byte(`{"server":` + jsonQuote(t, srv.URL) + `,"connector":` + jsonQuote(t, connector) + `,"workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":true}`)
	if err := store.WriteAtomicPrivate(local.root, registrationFile, legacyJSON); err != nil {
		t.Fatal(err)
	}

	loadCalls := 0
	saveCalls := 0
	manageCalls := 0
	local.save = func(vault.Target, context.Context, string) error {
		saveCalls++
		return errors.New("unexpected credential write")
	}
	local.load = func(vault.Target, context.Context) (string, error) {
		loadCalls++
		return "", errors.New("unexpected credential read")
	}
	local.manage = func(service.Command, context.Context, string, io.Writer) error {
		manageCalls++
		return errors.New("unexpected service call")
	}

	assertUnchanged := func(t *testing.T) {
		t.Helper()
		rawAfter, readErr := local.root.ReadFile(registrationFile)
		if readErr != nil || !bytes.Equal(rawAfter, legacyJSON) {
			t.Fatalf("legacy registration mutated: err=%v got=%q want=%q", readErr, rawAfter, legacyJSON)
		}
		if credFile != "" {
			credAfter, credErr := os.ReadFile(credFile)
			if credErr != nil || !bytes.Equal(credAfter, origCred) {
				t.Fatalf("credential file mutated: err=%v", credErr)
			}
		}
		if _, statErr := os.Lstat(filepath.Join(serviceDir, selfupdate.InstallationFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("legacy refusal wrote installation metadata: %v", statErr)
		}
		if svc.calls.Load() != 0 || loadCalls != 0 || saveCalls != 0 || manageCalls != 0 {
			t.Fatalf("unexpected side effects: redeem=%d load=%d save=%d manage=%d", svc.calls.Load(), loadCalls, saveCalls, manageCalls)
		}
	}

	// Repeat setup without interactive confirmation must refuse before reading stdin or touching credentials/services.
	var seenLegacyConfirm bool
	local.confirm = func(_ context.Context, s replacementSummary) error {
		seenLegacyConfirm = s.Kind == existingKindRegistered && s.CurrentLegacyNoFiles && s.CurrentWorkspace == testWorkspace
		return nonInteractiveConfirmationError()
	}
	rawCode := enrollmentToken(t)
	input := credentialPipe(t, rawCode+"\n")
	var out bytes.Buffer
	setupErr := local.setup(ctx, pairing{server: srv.URL, connector: connector}, input, &out, &out)
	if clikit.ExitCode(setupErr) != clikit.ExitConfig {
		t.Fatalf("setup reuse on legacy no_files = %v, want config error", setupErr)
	}
	if !seenLegacyConfirm {
		t.Fatal("setup on legacy no_files did not pass legacy flag to replacement confirmation")
	}
	unread, readErr := io.ReadAll(input)
	if readErr != nil || string(unread) != rawCode+"\n" {
		t.Fatalf("setup reuse consumed enrollment code: err=%v", readErr)
	}
	combined := out.String() + setupErr.Error() + hintOf(setupErr)
	assertNoSecretOrKeychainText(t, combined, rawCode, machine)
	assertUnchanged(t)

	// register, workdir rebind, start, and restart must all refuse at preflight.
	for _, args := range [][]string{
		{registerCommand},
		{registerCommand, "--workdir", otherProject},
		{"start"},
		{"restart"},
	} {
		var stdout, stderr bytes.Buffer
		code := local.resumeInstallation(ctx, args, &stdout, &stderr)
		if code != clikit.ExitConfig {
			t.Fatalf("resumeInstallation(%v) = (code=%d stderr=%q), want ExitConfig", args, code, stderr.String())
		}
		for _, want := range []string{"daemon unregister", "unpair"} {
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("resumeInstallation(%v) missing %q in stderr: %q", args, want, stderr.String())
			}
		}
		assertNoSecretOrKeychainText(t, stdout.String()+stderr.String(), rawCode, machine)
		assertUnchanged(t)
	}

	// Safe exit: describe (used by daemon status) and unpair must remain usable.
	var statusOut bytes.Buffer
	local.describe(&statusOut)
	if strings.Contains(statusOut.String(), "File tools") || !strings.Contains(statusOut.String(), "daemon unregister") {
		t.Fatalf("unexpected describe output for legacy registration: %q", statusOut.String())
	}
	assertNoSecretOrKeychainText(t, statusOut.String(), rawCode, machine)

	local.manage = func(service.Command, context.Context, string, io.Writer) error {
		return errors.New("service exists")
	}
	if err := local.unpair(ctx, pairing{connector: connector, workspace: testWorkspace}); err == nil {
		t.Fatal("unpair succeeded while service was still registered")
	}
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	if err := local.unpair(ctx, pairing{connector: connector, workspace: testWorkspace}); err != nil {
		t.Fatalf("unpair failed on legacy no_files registration: %v", err)
	}
	if _, exists, postErr := local.read(); postErr != nil || exists {
		t.Fatalf("legacy registration remained after unpair: exists=%t err=%v", exists, postErr)
	}

	// Pending legacy no_files registration refuses activation and clears via --pending unpair.
	pendingJSON := []byte(`{"server":` + jsonQuote(t, srv.URL) + `,"connector":` + jsonQuote(t, connector) + `,"workspace_id":"","workdir":` + jsonQuote(t, project) + `,"no_files":true}`)
	if err := store.WriteAtomicPrivate(local.root, registrationFile, pendingJSON); err != nil {
		t.Fatal(err)
	}
	pendingInput := credentialPipe(t, rawCode+"\n")
	if pendingErr := local.setup(ctx, pairing{server: srv.URL, connector: connector}, pendingInput, io.Discard, io.Discard); clikit.ExitCode(pendingErr) != clikit.ExitConfig {
		t.Fatalf("pending legacy setup = %v, want config error", pendingErr)
	}
	if pendingUnread, pErr := io.ReadAll(pendingInput); pErr != nil || string(pendingUnread) != rawCode+"\n" {
		t.Fatalf("pending legacy setup consumed code: err=%v", pErr)
	}
	for _, args := range [][]string{{registerCommand}, {"start"}, {"restart"}} {
		if code := local.resumeInstallation(ctx, args, io.Discard, io.Discard); code != clikit.ExitConfig {
			t.Fatalf("pending legacy resumeInstallation(%v) = %d, want ExitConfig", args, code)
		}
	}
	if err := local.unpair(ctx, pairing{connector: connector, pending: true}); err != nil {
		t.Fatalf("pending legacy unpair failed: %v", err)
	}
	if _, exists, postErr := local.read(); postErr != nil || exists {
		t.Fatalf("pending legacy registration remained after unpair: exists=%t err=%v", exists, postErr)
	}
}

func TestResumeInstallationPreservesMetadataForForeignService(t *testing.T) {
	platform, binName, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	statusCmd, err := service.Parse("status", nil)
	if err != nil {
		t.Fatal(err)
	}
	machine := machineCredential(t)
	prevDiscover := discoverInstallationFunc
	t.Cleanup(func() { discoverInstallationFunc = prevDiscover })

	setupCase := func(t *testing.T) (*installation, registration, selfupdate.Installation, selfupdate.Installation) {
		t.Helper()
		local, project := testInstallation(t)
		r := registration{
			Server:    "https://api.example",
			Connector: "https://connector.example",
			Workspace: testWorkspace,
			Workdir:   project,
		}
		if writeErr := local.write(r); writeErr != nil {
			t.Fatal(writeErr)
		}
		oldNative := filepath.Join(filepath.Dir(project), "old-install", "bin", binName)
		oldInst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://old.example/cli",
			Channel:    "stable",
			Platform:   platform,
			Native:     oldNative,
			AutoUpdate: true,
		}
		if saveErr := selfupdate.Save(local.root, oldInst); saveErr != nil {
			t.Fatal(saveErr)
		}
		newInst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://new.example/cli",
			Channel:    "stable",
			Platform:   platform,
			Native:     local.launcher,
			AutoUpdate: true,
		}
		discoverInstallationFunc = func(string, string, bool) (selfupdate.Installation, error) {
			return newInst, nil
		}
		local.load = func(vault.Target, context.Context) (string, error) { return machine, nil }
		return local, r, oldInst, newInst
	}

	const existingErr = "another daemon service is registered; inspect it with memoh daemon status"
	for _, tc := range []struct {
		name      string
		absentErr error
		statusErr error
	}{
		{
			name:      "unix foreign unit on absent check",
			absentErr: errors.New("refusing to manage an unrecognized or modified user unit"),
		},
		{
			name:      "windows foreign task on status check",
			absentErr: errors.New(existingErr),
			statusErr: errors.New("refusing to manage a different or modified Memoh task; unregister the original task before changing its settings"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, r, oldInst, _ := setupCase(t)
			activated := false
			local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
				if cmd == service.CheckAbsent() {
					return tc.absentErr
				}
				if cmd == statusCmd {
					return tc.statusErr
				}
				if _, id, _ := cmd.Pairing(); id != "" {
					activated = true
				}
				return errors.New("unexpected service call")
			}
			var out, stderr bytes.Buffer
			code := local.resumeInstallation(t.Context(), []string{registerCommand}, &out, &stderr)
			if code != clikit.ExitConfig || activated {
				t.Fatalf("resumeInstallation = (code=%d activated=%t stderr=%q), want refusal before activation", code, activated, stderr.String())
			}
			wantCmd := (&installation{launcher: oldInst.Native}).launcherCommand() + " daemon unregister"
			if !strings.Contains(stderr.String(), wantCmd) {
				t.Fatalf("stderr = %q, want recovery command %q", stderr.String(), wantCmd)
			}
			gotInst, exists, loadErr := selfupdate.Load(local.root)
			if loadErr != nil || !exists || gotInst != oldInst {
				t.Fatalf("installation metadata mutated: got=%+v exists=%t err=%v want=%+v", gotInst, exists, loadErr, oldInst)
			}
			if gotReg, regOK, readErr := local.read(); readErr != nil || !regOK || gotReg != r {
				t.Fatalf("registration mutated: got=%+v ok=%t err=%v", gotReg, regOK, readErr)
			}
		})
	}

	t.Run("allows owned stopped service", func(t *testing.T) {
		local, _, _, newInst := setupCase(t)
		statusCalls := 0
		activated := false
		local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
			if cmd == service.CheckAbsent() {
				return errors.New(existingErr)
			}
			if cmd == statusCmd {
				statusCalls++
				if statusCalls == 1 {
					return errors.New("daemon service is not active")
				}
				return nil
			}
			if _, id, _ := cmd.Pairing(); id != "" {
				activated = true
			}
			return nil
		}
		var out, stderr bytes.Buffer
		if code := local.resumeInstallation(t.Context(), []string{registerCommand}, &out, &stderr); code != 0 || !activated {
			t.Fatalf("resumeInstallation for owned stopped service = (code=%d activated=%t stderr=%q)", code, activated, stderr.String())
		}
		gotInst, exists, loadErr := selfupdate.Load(local.root)
		if loadErr != nil || !exists || gotInst != newInst {
			t.Fatalf("installation metadata not updated: got=%+v exists=%t err=%v want=%+v", gotInst, exists, loadErr, newInst)
		}
	})

	t.Run("allows absent service", func(t *testing.T) {
		local, _, _, newInst := setupCase(t)
		activated := false
		local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
			if _, id, _ := cmd.Pairing(); id != "" {
				activated = true
			}
			return nil
		}
		var out, stderr bytes.Buffer
		if code := local.resumeInstallation(t.Context(), []string{registerCommand}, &out, &stderr); code != 0 || !activated {
			t.Fatalf("resumeInstallation for absent service = (code=%d activated=%t stderr=%q)", code, activated, stderr.String())
		}
		gotInst, exists, loadErr := selfupdate.Load(local.root)
		if loadErr != nil || !exists || gotInst != newInst {
			t.Fatalf("installation metadata not updated: got=%+v exists=%t err=%v want=%+v", gotInst, exists, loadErr, newInst)
		}
	})
}
