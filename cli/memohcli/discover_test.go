package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/server/bootstrap"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type staticResolverFunc func(context.Context, iampub.CredentialRequest) (authctx.AuthContext, error)

type catalogOnlyServer struct {
	sitev1connect.UnimplementedSiteServiceHandler
	mu       sync.Mutex
	calls    atomic.Int32
	lastAuth string
	lastTeam string
	handler  func(ctx context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error)
}

func (fn staticResolverFunc) ResolveCredential(ctx context.Context, in iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	ac, err := fn(ctx, in)
	return ac, nil, err
}

func (s *catalogOnlyServer) GetCliCatalog(ctx context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
	return s.handler(ctx, req)
}

func newCatalogTestServer(t *testing.T, fn func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error)) (*catalogOnlyServer, *httptest.Server) {
	t.Helper()
	svc := &catalogOnlyServer{handler: fn}
	cs := connect.NewServer()
	sitev1connect.RegisterSiteServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.calls.Add(1)
		svc.mu.Lock()
		svc.lastAuth = r.Header.Get("Authorization")
		svc.lastTeam = r.Header.Get(httpkit.DefaultTenantHeader)
		svc.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return svc, srv
}

func collectNonLocalLeafPaths(parent *clikit.Command, prefix []string, ancestorLocal bool, out *[]string) {
	for _, sub := range parent.Subcommands {
		if sub.Hidden {
			continue
		}
		isLocal := ancestorLocal || sub.LocalOnly
		path := append(slices.Clone(prefix), sub.Name)
		if len(sub.Subcommands) == 0 {
			if !isLocal {
				*out = append(*out, strings.Join(path, " "))
			}
			continue
		}
		collectNonLocalLeafPaths(sub, path, isLocal, out)
	}
}

func TestServerCatalogAndCustomerCLIRemoteLeafParity(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	allPerms := []authctx.Permission{
		iampub.PermSelfRead,
		iampub.PermTenantRead,
		iampub.PermTenantWrite,
		iampub.PermMemberRead,
		iampub.PermMemberWrite,
		iampub.PermMemberManage,
		iampub.PermInvitationManage,
		iampub.PermTenantKeyManage,
		iampub.PermPATManage,
		sessionpub.PermChatUse,
		sessionpub.PermProvidersRead,
		sessionpub.PermProvidersWrite,
		workspacepub.PermUse,
		workspacepub.PermManage,
		notifpub.PermInboxRead,
		notifpub.PermInboxWrite,
	}
	fullSessionCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        uuid.NewV7(),
		TenantID:       uuid.NewV7(),
		Permissions:    allPerms,
	})
	resp, err := asm.Site.GetCliCatalog(fullSessionCtx, sitepub.CliCatalogRequest{
		ClientSurfaces: memohcli.CatalogClientSurfaces(),
	})
	if err != nil {
		t.Fatalf("Site.GetCliCatalog: %v", err)
	}
	serverPaths := make([]string, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		serverPaths = append(serverPaths, strings.Join(e.Path, " "))
	}
	slices.Sort(serverPaths)

	app := memohcli.NewApp()
	var cliPaths []string
	collectNonLocalLeafPaths(app.Root, nil, false, &cliPaths)
	slices.Sort(cliPaths)

	for _, p := range cliPaths {
		if !slices.Contains(serverPaths, p) {
			t.Errorf("memohcli remote leaf %q is missing from server GetCliCatalog", p)
		}
	}
	for _, p := range serverPaths {
		if !slices.Contains(cliPaths, p) {
			t.Errorf("server GetCliCatalog returned fake or local-only command %q not in memohcli remote tree", p)
		}
	}
}

func TestDiscoveryUnauthenticatedNeverHitsNetworkAndNeverLeaksRemoteCommands(t *testing.T) {
	t.Parallel()

	svc, srv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		t.Error("unauthenticated discovery must not call the server")
		return &sitev1.GetCliCatalogResponse{}, nil
	})
	xdgDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return xdgDir
		case runtime.EnvServer:
			return srv.URL
		default:
			return ""
		}
	}

	for _, rootArgs := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), rootArgs); code != clikit.ExitOK {
			t.Fatalf("root %v exit=%d stderr=%s", rootArgs, code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{"Remote Commands (unauthenticated):", "Local Commands:", "memoh config login", "memoh profile list", "memoh version"} {
			if !strings.Contains(out, want) {
				t.Errorf("root %v missing %q:\n%s", rootArgs, want, out)
			}
		}
		for _, forbidden := range []string{"memoh agent", "memoh session", "memoh provider", "memoh team", "memoh daemon", "memoh setup", "memoh unpair"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("root %v leaked %q:\n%s", rootArgs, forbidden, out)
			}
		}
	}

	// Remote help fails non-zero with unauthenticated code and zero network calls.
	for _, remoteArgs := range [][]string{{"agent", "--help", "--json"}, {"help", "agent", "read", "--json"}, {"provider", "--help", "--json"}} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), remoteArgs); code != clikit.ExitNoPerm {
			t.Fatalf("%v exit=%d want %d; stdout=%q stderr=%q", remoteArgs, code, clikit.ExitNoPerm, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("%v leaked stdout: %q", remoteArgs, stdout.String())
		}
		var env map[string]clikit.ErrorReport
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("%v stderr not JSON: %v\n%s", remoteArgs, err, stderr.String())
		}
		if env["error"].Code != "unauthenticated" {
			t.Fatalf("%v code=%q want unauthenticated", remoteArgs, env["error"].Code)
		}
	}

	if svc.calls.Load() != 0 {
		t.Fatalf("expected 0 backend calls while unauthenticated, got %d", svc.calls.Load())
	}
}

func TestDiscoveryMemberVsAdminProfilesAndTenantSwitching(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	memberID := uuid.NewV7()
	adminID := uuid.NewV7()
	memberTok, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatalf("generate member token: %v", err)
	}
	adminTok, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatalf("generate admin token: %v", err)
	}

	resolver := staticResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		switch in.Token {
		case memberTok:
			perms := []authctx.Permission{
				iampub.PermSelfRead, iampub.PermTenantRead, iampub.PermMemberRead,
				sessionpub.PermChatUse, sessionpub.PermProvidersRead, workspacepub.PermUse,
			}
			if in.TenantID == tenantB {
				// On tenant B this member has only tenant:read (narrower than tenant A).
				perms = []authctx.Permission{iampub.PermTenantRead}
			}
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        memberID,
				TenantID:       in.TenantID,
				Permissions:    perms,
			}, nil
		case adminTok:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        adminID,
				TenantID:       in.TenantID,
				Permissions: []authctx.Permission{
					iampub.PermSelfRead, iampub.PermTenantRead, iampub.PermTenantWrite,
					iampub.PermMemberRead, iampub.PermMemberManage, iampub.PermInvitationManage,
					iampub.PermTenantKeyManage, sessionpub.PermChatUse,
					sessionpub.PermProvidersRead, sessionpub.PermProvidersWrite, workspacepub.PermUse,
				},
			}, nil
		default:
			return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid token")
		}
	})

	auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: cfg.IAM.SessionCookieName,
		TenantHeader:      cfg.Edge.TenantHeader,
		SingleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
	}, resolver)
	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(asm.PublicRouter, cfg.Edge, auth, nil))
	pubSrv.Start()

	xdgDir := t.TempDir()
	store, err := clikit.NewStore("memoh", func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if saveErr := store.Save(&clikit.Config{
		CurrentProfile: "member",
		Profiles: map[string]*clikit.Profile{
			"member": {Server: pubSrv.URL, Token: memberTok, TenantID: iampub.FormatTenantID(tenantA)},
			"admin":  {Server: pubSrv.URL, Token: adminTok, TenantID: iampub.FormatTenantID(tenantA)},
		},
	}); saveErr != nil {
		t.Fatalf("store.Save: %v", saveErr)
	}

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	// 1. Root help as member shows complete backend forms and hides admin commands.
	if code := app.Run(t.Context(), []string{"--profile", "member", "--help"}); code != clikit.ExitOK {
		t.Fatalf("member root help exit=%d stderr=%s", code, stderr.String())
	}
	memberRoot := stdout.String()
	for _, want := range []string{
		"Remote Commands:",
		"memoh agent read --agent ID",
		"memoh agent sql (--query SQL | --file PATH | --schema)",
		"memoh session sql (--query SQL | --file PATH | --schema)",
		"memoh session new (--provider ID | --acp-client ID)",
		"memoh session stop <uuid>",
		"memoh provider list",
	} {
		if !strings.Contains(memberRoot, want) {
			t.Errorf("member root help missing %q:\n%s", want, memberRoot)
		}
	}
	for _, forbidden := range []string{"memoh provider delete", "memoh acp client add", "memoh team member-remove"} {
		if strings.Contains(memberRoot, forbidden) {
			t.Errorf("member root help leaked admin command %q:\n%s", forbidden, memberRoot)
		}
	}

	// 2. Same app instance with --profile admin gets admin commands immediately (zero cross-identity reuse).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "admin", "--help"}); code != clikit.ExitOK {
		t.Fatalf("admin root help exit=%d stderr=%s", code, stderr.String())
	}
	adminRoot := stdout.String()
	for _, want := range []string{"memoh provider delete", "memoh acp client add", "memoh team member-remove"} {
		if !strings.Contains(adminRoot, want) {
			t.Errorf("admin root help missing %q:\n%s", want, adminRoot)
		}
	}

	// 3. Switching --team on the same profile changes the catalog per invocation (zero cross-tenant reuse).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "member", "--team", iampub.FormatTenantID(tenantB), "--help"}); code != clikit.ExitOK {
		t.Fatalf("member tenant B help exit=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "memoh agent read") || strings.Contains(stdout.String(), "memoh session ") ||
		!strings.Contains(stdout.String(), "memoh team get") {
		t.Fatalf("tenant B help did not reflect narrowed tenant permissions:\n%s", stdout.String())
	}

	// 4. Group help lists ONLY that group's authorized commands.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "member", "provider", "--help"}); code != clikit.ExitOK {
		t.Fatalf("member provider --help exit=%d stderr=%s", code, stderr.String())
	}
	provHelp := stdout.String()
	if !strings.Contains(provHelp, "memoh provider list") || !strings.Contains(provHelp, "memoh provider models list") {
		t.Fatalf("provider --help missing authorized entries:\n%s", provHelp)
	}
	for _, forbidden := range []string{"memoh provider delete", "memoh provider test", "memoh agent"} {
		if strings.Contains(provHelp, forbidden) {
			t.Errorf("provider --help leaked %q:\n%s", forbidden, provHelp)
		}
	}

	// 5. Leaf help preserves full usage form and detailed description.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "member", "agent", "sql", "--help"}); code != clikit.ExitOK {
		t.Fatalf("agent sql --help exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "memoh agent sql (--query SQL | --file PATH | --schema)") ||
		!strings.Contains(stdout.String(), "read-only SELECT query") {
		t.Fatalf("agent sql leaf help missing form or detail:\n%s", stdout.String())
	}

	// 6. `memoh tool help` preserves caller profile, team, and output flags when recursing.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "admin", "tool", "help", "provider"}); code != clikit.ExitOK {
		t.Fatalf("admin tool help provider exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "memoh provider delete") {
		t.Fatalf("tool help dropped --profile admin context:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "member", "--team", iampub.FormatTenantID(tenantB), "tool", "help", "agent", "--json", "--compact", "--no-input"}); code != clikit.ExitUsage {
		t.Fatalf("narrow tenant tool help agent exit=%d want %d; stdout=%q stderr=%q", code, clikit.ExitUsage, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || !strings.HasPrefix(strings.TrimSpace(stderr.String()), `{"error":`) || strings.Contains(strings.TrimSpace(stderr.String()), "\n") {
		t.Fatalf("tool help failed to preserve --json --compact error formatting: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// 7. `memoh tool list` reflects backend authorization per profile/team (never dumping local root commands).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "member", "--team", iampub.FormatTenantID(tenantB), "tool", "list", "--json"}); code != clikit.ExitOK {
		t.Fatalf("narrow tenant tool list exit=%d stderr=%s", code, stderr.String())
	}
	var narrowGroups []string
	if err := json.Unmarshal(stdout.Bytes(), &narrowGroups); err != nil {
		t.Fatalf("unmarshal narrow tool list: %v\n%s", err, stdout.String())
	}
	if !slices.Contains(narrowGroups, "team") || slices.Contains(narrowGroups, "agent") || slices.Contains(narrowGroups, "provider") || slices.Contains(narrowGroups, "config") {
		t.Fatalf("narrow tenant tool list leaked unauthorized or local commands: %v", narrowGroups)
	}
}

func TestDiscoveryOfflineBackendErrorPermissionDeniedEmptyAndLocalOfflineCommands(t *testing.T) {
	t.Parallel()

	// Find an unused loopback port for deterministic offline dial refusal.
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	_, err500Srv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		return nil, connect.NewError(connect.CodeInternal, "catalog database failure")
	})
	_, err503Srv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, "mcp dependency store failed")
	})
	_, deniedSrv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, "tenant read denied")
	})
	_, invalidSrv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		return &sitev1.GetCliCatalogResponse{
			Entries: []*sitev1.CliCatalogEntry{{Path: []string{"agent", "read"}, Kind: sitev1.CliCommandKind_CLI_COMMAND_KIND_UNSPECIFIED}},
		}, nil
	})
	_, emptySrv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
		return &sitev1.GetCliCatalogResponse{}, nil
	})

	cases := []struct {
		name           string
		serverURL      string
		wantRootBanner string
		wantRemoteExit int
		wantJSONCode   string
	}{
		{
			name:           "offline",
			serverURL:      "http://" + closedAddr,
			wantRootBanner: "Remote Commands (offline):",
			wantRemoteExit: clikit.ExitUnavailable,
			wantJSONCode:   "unavailable",
		},
		{
			name:           "backend_500",
			serverURL:      err500Srv.URL,
			wantRootBanner: "Remote Commands (backend error):",
			wantRemoteExit: clikit.ExitUnavailable,
			wantJSONCode:   "internal",
		},
		{
			name:           "backend_503_dependency",
			serverURL:      err503Srv.URL,
			wantRootBanner: "Remote Commands (backend error):",
			wantRemoteExit: clikit.ExitUnavailable,
			wantJSONCode:   "internal",
		},
		{
			name:           "backend_invalid_entry",
			serverURL:      invalidSrv.URL,
			wantRootBanner: "Remote Commands (backend error):",
			wantRemoteExit: clikit.ExitUnavailable,
			wantJSONCode:   "internal",
		},
		{
			name:           "permission_denied",
			serverURL:      deniedSrv.URL,
			wantRootBanner: "Remote Commands (permission denied):",
			wantRemoteExit: clikit.ExitNoPerm,
			wantJSONCode:   "permission_denied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
			app.Stdout = &stdout
			app.Stderr = &stderr
			xdg := t.TempDir()
			app.Getenv = func(k string) string {
				switch k {
				case "XDG_CONFIG_HOME":
					return xdg
				case runtime.EnvServer:
					return tc.serverURL
				case runtime.EnvToken:
					return "mc_pat_test"
				default:
					return ""
				}
			}

			if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
				t.Fatalf("root --help exit=%d stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantRootBanner) || !strings.Contains(stdout.String(), "Local Commands:") {
				t.Fatalf("root --help missing %q:\n%s", tc.wantRootBanner, stdout.String())
			}
			if strings.Contains(stdout.String(), "memoh agent") || strings.Contains(stdout.String(), "memoh provider") {
				t.Fatalf("root --help fell back to static remote commands:\n%s", stdout.String())
			}

			stdout.Reset()
			stderr.Reset()
			if code := app.Run(t.Context(), []string{"agent", "--help", "--json"}); code != tc.wantRemoteExit {
				t.Fatalf("agent --help exit=%d want %d; stdout=%q stderr=%q", code, tc.wantRemoteExit, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("remote help leaked stdout: %q", stdout.String())
			}
			var env map[string]clikit.ErrorReport
			if unmarshalErr := json.Unmarshal(stderr.Bytes(), &env); unmarshalErr != nil {
				t.Fatalf("stderr not JSON: %v\n%s", unmarshalErr, stderr.String())
			}
			if env["error"].Code != tc.wantJSONCode {
				t.Fatalf("error code = %q, want %q", env["error"].Code, tc.wantJSONCode)
			}

			// `memoh tool list` must also propagate discovery failures without falling back to local static commands.
			stdout.Reset()
			stderr.Reset()
			if code := app.Run(t.Context(), []string{"tool", "list", "--json"}); code != tc.wantRemoteExit {
				t.Fatalf("tool list exit=%d want %d; stdout=%q stderr=%q", code, tc.wantRemoteExit, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("tool list leaked stdout on error: %q", stdout.String())
			}
			var listErrEnv map[string]clikit.ErrorReport
			if unmarshalErr := json.Unmarshal(stderr.Bytes(), &listErrEnv); unmarshalErr != nil {
				t.Fatalf("tool list stderr not JSON: %v\n%s", unmarshalErr, stderr.String())
			}
			if listErrEnv["error"].Code != tc.wantJSONCode {
				t.Fatalf("tool list error code = %q, want %q", listErrEnv["error"].Code, tc.wantJSONCode)
			}
		})
	}

	t.Run("authorized_empty_catalog", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
		app.Stdout = &stdout
		app.Stderr = &stderr
		xdg := t.TempDir()
		app.Getenv = func(k string) string {
			switch k {
			case "XDG_CONFIG_HOME":
				return xdg
			case runtime.EnvServer:
				return emptySrv.URL
			case runtime.EnvToken:
				return "mc_pat_test"
			default:
				return ""
			}
		}
		if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
			t.Fatalf("--help exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Remote Commands:\n  (none authorized)") {
			t.Fatalf("expected (none authorized) banner:\n%s", stdout.String())
		}
		if strings.Contains(stdout.String(), "memoh agent") {
			t.Fatalf("empty catalog leaked static remote commands:\n%s", stdout.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), []string{"agent", "--help"}); code != clikit.ExitUsage {
			t.Fatalf("empty catalog agent --help exit=%d want %d", code, clikit.ExitUsage)
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), []string{"tool", "list", "--json"}); code != clikit.ExitOK {
			t.Fatalf("empty catalog tool list exit=%d stderr=%s", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "[]" {
			t.Fatalf("empty catalog tool list JSON = %q, want []", stdout.String())
		}
	})

	t.Run("advertises_v2_client_surface_and_preserves_server_token_on_tool_help", func(t *testing.T) {
		t.Parallel()
		var gotSurfaces []string
		recSvc, recSrv := newCatalogTestServer(t, func(_ context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
			gotSurfaces = slices.Clone(req.GetClientSurfaces())
			return &sitev1.GetCliCatalogResponse{
				Entries: []*sitev1.CliCatalogEntry{{
					Path:    []string{"workspace", "list"},
					Group:   "workspace",
					Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
					Summary: "List workspaces",
					Forms:   []string{"memoh workspace list"},
				}},
			}, nil
		})
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp()
		app.Stdout = &stdout
		app.Stderr = &stderr
		xdg := t.TempDir()
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}
		if code := app.Run(t.Context(), []string{
			"--server", recSrv.URL, "--token", "mc_pat_explicit", "--team", "tnt_explicit",
			"tool", "help", "workspace",
		}); code != clikit.ExitOK {
			t.Fatalf("tool help workspace exit=%d stderr=%s", code, stderr.String())
		}
		recSvc.mu.Lock()
		gotAuth := recSvc.lastAuth
		gotTeam := recSvc.lastTeam
		recSvc.mu.Unlock()
		if gotAuth != "Bearer mc_pat_explicit" || gotTeam != "tnt_explicit" {
			t.Fatalf("tool help dropped explicit flags: auth=%q team=%q", gotAuth, gotTeam)
		}
		if !slices.Contains(gotSurfaces, "customer_cli") || !slices.Contains(gotSurfaces, "customer_cli_v2") {
			t.Fatalf("unexpected client surfaces: %v", gotSurfaces)
		}
	})

	t.Run("local_commands_work_offline_without_backend_call", func(t *testing.T) {
		t.Parallel()
		svc, srv := newCatalogTestServer(t, func(context.Context, *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
			t.Error("local-only command help must not query the backend")
			return &sitev1.GetCliCatalogResponse{}, nil
		})
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp(
			memohcli.WithVersion("2.0.0-test"),
			memohcli.WithLocalCommands(
				&clikit.Command{Name: "setup", Short: "Register this machine", Usage: "--server URL [--workdir DIR]"},
				&clikit.Command{Name: "daemon", Short: "Manage local background service", Usage: "status | start | stop"},
			),
		)
		app.Stdout = &stdout
		app.Stderr = &stderr
		xdg := t.TempDir()
		app.Getenv = func(k string) string {
			switch k {
			case "XDG_CONFIG_HOME":
				return xdg
			case runtime.EnvServer:
				return srv.URL
			case runtime.EnvToken:
				return "mc_pat_test"
			default:
				return ""
			}
		}

		for _, args := range [][]string{
			{"config", "--help"},
			{"config", "login", "--help"},
			{"auth", "login", "--help"},
			{"profile", "--help"},
			{"version", "--help"},
			{"version"},
			{"setup", "--help"},
			{"daemon", "--help"},
		} {
			stdout.Reset()
			stderr.Reset()
			if code := app.Run(t.Context(), args); code != clikit.ExitOK {
				t.Fatalf("local %v exit=%d stderr=%s", args, code, stderr.String())
			}
		}
		if svc.calls.Load() != 0 {
			t.Fatalf("local commands triggered %d unexpected catalog RPCs", svc.calls.Load())
		}
	})
}
