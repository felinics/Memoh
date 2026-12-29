package cliapp

import (
	"bytes"
	"context"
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
	"github.com/felinics/memoh/v2/daemon/internal/service"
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
				return &workspacev1.RedeemConnectTokenResponse{WorkspaceId: testWorkspace, CredentialToken: machine}, nil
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
			local.manage = func(cmd service.Command, _ context.Context, launcher string, _ io.Writer) error {
				calls++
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
				return nil
			}
			var out bytes.Buffer
			err = local.setup(t.Context(), p, code, &out)
			if (err == nil) != (failure == "success") {
				t.Fatalf("unexpected setup outcome: %v", err)
			}
			if strings.Contains(out.String(), machine) || strings.Contains(out.String(), code.raw) || strings.Contains(out.String(), "Connected") {
				t.Fatal("unsafe or unconfirmed output")
			}
			if failure == "manager" || failure == "store unavailable" {
				if svc.calls.Load() != 0 || saved {
					t.Fatal("preflight spent the token")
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
				if failure == "lost reply" && local.setup(t.Context(), p, code, &out) == nil {
					t.Fatal("accepted uncertain exchange")
				}
			} else {
				if err = local.resume(t.Context(), "register", "", &out); err != nil {
					t.Fatal(err)
				}
				if err = local.setup(t.Context(), p, code, &out); err != nil {
					t.Fatal(err)
				}
				p.connector = "https://other.example"
				if local.setup(t.Context(), p, code, &out) == nil {
					t.Fatal("changed destination")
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
	cmd, err := i.prepare(registration{Connector: "https://example.org", Workdir: project, NoFiles: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, root := cmd.Pairing(); root != "" {
		t.Fatal("enabled file access for --no-files")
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
	if local.setup(ctx, pairing{server: r.Server, connector: r.Connector, workdir: second}, enrollmentCode{}, io.Discard) == nil {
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
