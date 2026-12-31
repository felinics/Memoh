package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type fakeCustomerServer struct {
	iamv1connect.UnimplementedAuthServiceHandler
	iamv1connect.UnimplementedAccountServiceHandler
	iamv1connect.UnimplementedTenantServiceHandler
	iamv1connect.UnimplementedCredentialServiceHandler
	notificationsv1connect.UnimplementedNotificationServiceHandler
	sitev1connect.UnimplementedSiteServiceHandler

	polls             atomic.Int32
	requests          atomic.Int32
	createTeamCalls   atomic.Int32
	mu                sync.Mutex
	lastAuth          string
	lastTenantHdr     string
	lastStartDeviceIn *iamv1.StartDeviceAuthorizationRequest
	lastCreatePATIn   *iamv1.CreatePersonalAccessTokenRequest
	lastCreateTeamIn  *iamv1.CreateTenantRequest
	lastUpdateTeamIn  *iamv1.UpdateTenantRequest
	lastMemberRoleIn  *iamv1.UpdateTenantMemberRoleRequest
	lastRemoveUserID  string
	lastInviteToken   string
	lastScopesIn      *iamv1.GetGrantableScopesRequest
	lastPrefsSetIn    *notifv1.UpdatePreferencesRequest
	lastPrefsResetIn  *notifv1.ResetPreferencesRequest
}

func (s *fakeCustomerServer) StartDeviceAuthorization(_ context.Context, req *iamv1.StartDeviceAuthorizationRequest) (*iamv1.StartDeviceAuthorizationResponse, error) {
	s.mu.Lock()
	s.lastStartDeviceIn = req
	s.mu.Unlock()
	return &iamv1.StartDeviceAuthorizationResponse{
		DeviceCode:              "dev_code_1",
		UserCode:                "BCDF-GHJK",
		VerificationUri:         "https://app.example.test/device",
		VerificationUriComplete: "https://app.example.test/device?code=BCDF-GHJK",
		ExpiresIn:               600,
		Interval:                1,
	}, nil
}

func (s *fakeCustomerServer) PollDeviceToken(_ context.Context, req *iamv1.PollDeviceTokenRequest) (*iamv1.PollDeviceTokenResponse, error) {
	if req.GetDeviceCode() != "dev_code_1" {
		return nil, connect.NewError(connect.CodeNotFound, "unknown device code")
	}
	if s.polls.Add(1) == 1 {
		ce := connect.NewError(connect.CodeFailedPrecondition, "pending")
		det, _ := connectproto.NewErrorDetail(&commonv1.ErrorDetail{Code: iampub.CodeDeviceAuthorizationPending})
		return nil, ce.WithDetail(det)
	}
	return &iamv1.PollDeviceTokenResponse{
		AccessToken: "mc_pat_test_device_token",
		TokenType:   "Bearer",
		ExpiresAt:   timestamppb.New(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)),
		Pat:         &iamv1.PersonalAccessToken{Id: "pat_1", Name: "memohctl"},
	}, nil
}

func (s *fakeCustomerServer) LoginWithPassword(_ context.Context, req *iamv1.LoginWithPasswordRequest) (*iamv1.LoginWithPasswordResponse, error) {
	if req.GetEmail() != "alice@example.test" || req.GetPassword() != "s3cret" {
		return nil, connect.NewError(connect.CodeUnauthenticated, "invalid credentials")
	}
	return &iamv1.LoginWithPasswordResponse{
		ActiveTenantId: "tnt_1",
		MfaTicket:      "mfa_ticket_1",
	}, nil
}

func (s *fakeCustomerServer) VerifyMFAChallenge(_ context.Context, req *iamv1.VerifyMFAChallengeRequest) (*iamv1.VerifyMFAChallengeResponse, error) {
	if req.GetMfaTicket() != "mfa_ticket_1" || req.GetTotpCode() != "123456" {
		return nil, connect.NewError(connect.CodeUnauthenticated, "invalid mfa code")
	}
	return &iamv1.VerifyMFAChallengeResponse{ActiveTenantId: "tnt_2"}, nil
}

func (s *fakeCustomerServer) CreatePersonalAccessToken(_ context.Context, req *iamv1.CreatePersonalAccessTokenRequest) (*iamv1.CreatePersonalAccessTokenResponse, error) {
	s.mu.Lock()
	s.lastCreatePATIn = req
	s.mu.Unlock()
	return &iamv1.CreatePersonalAccessTokenResponse{
		RawToken: "mc_pat_from_prompt_login",
		Token: &iamv1.PersonalAccessToken{
			Id:        "pat_prompt_1",
			Name:      req.GetName(),
			ExpiresAt: timestamppb.New(time.Date(2027, 7, 1, 0, 0, 0, 0, time.UTC)),
		},
	}, nil
}

func (s *fakeCustomerServer) Logout(_ context.Context, _ *iamv1.LogoutRequest) (*iamv1.LogoutResponse, error) {
	return &iamv1.LogoutResponse{}, nil
}

func (s *fakeCustomerServer) RevokePersonalAccessToken(_ context.Context, _ *iamv1.RevokePersonalAccessTokenRequest) (*iamv1.RevokePersonalAccessTokenResponse, error) {
	return &iamv1.RevokePersonalAccessTokenResponse{}, nil
}

func (s *fakeCustomerServer) GetMe(_ context.Context, _ *iamv1.GetMeRequest) (*iamv1.GetMeResponse, error) {
	auth, _ := s.headers()
	if auth == "Bearer mc_pat_bad" {
		return nil, connect.NewError(connect.CodeUnauthenticated, "token revoked")
	}
	return &iamv1.GetMeResponse{
		User: &iamv1.User{Id: "usr_1", Email: "alice@example.test", DisplayName: "Alice", Handle: "alice"},
	}, nil
}

func (s *fakeCustomerServer) ListMyTenants(_ context.Context, req *iamv1.ListMyTenantsRequest) (*iamv1.ListMyTenantsResponse, error) {
	if req.GetPageToken() == "page-2" {
		return &iamv1.ListMyTenantsResponse{
			Items: []*iamv1.TenantMembership{
				{Tenant: &iamv1.Tenant{Id: "tnt_2", Slug: "beta", DisplayName: "Beta"}},
			},
		}, nil
	}
	return &iamv1.ListMyTenantsResponse{
		Items: []*iamv1.TenantMembership{
			{Tenant: &iamv1.Tenant{Id: "tnt_1", Slug: "acme", DisplayName: "Acme"}},
		},
		NextPageToken: "page-2",
	}, nil
}

func (s *fakeCustomerServer) GetCurrentTenant(_ context.Context, _ *iamv1.GetCurrentTenantRequest) (*iamv1.GetCurrentTenantResponse, error) {
	_, tenant := s.headers()
	if tenant == "" {
		return nil, connect.NewError(connect.CodePermissionDenied, "active tenant context required")
	}
	return &iamv1.GetCurrentTenantResponse{
		Tenant: &iamv1.Tenant{Id: tenant, Slug: "beta", DisplayName: "Beta"},
		MyRole: "OWNER",
	}, nil
}

func (s *fakeCustomerServer) CreateTenant(_ context.Context, req *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
	s.createTeamCalls.Add(1)
	s.mu.Lock()
	s.lastCreateTeamIn = req
	s.mu.Unlock()
	slug := req.GetSlug()
	if slug == "" {
		slug = "auto-generated-123456"
	}
	return &iamv1.CreateTenantResponse{
		Membership: &iamv1.TenantMembership{
			Tenant: &iamv1.Tenant{Id: "tnt_new", Slug: slug, DisplayName: req.GetDisplayName()},
		},
	}, nil
}

func (s *fakeCustomerServer) AcceptTenantInvitation(_ context.Context, req *iamv1.AcceptTenantInvitationRequest) (*iamv1.AcceptTenantInvitationResponse, error) {
	s.mu.Lock()
	s.lastInviteToken = req.GetToken()
	s.mu.Unlock()
	return &iamv1.AcceptTenantInvitationResponse{
		Membership: &iamv1.TenantMembership{
			Tenant: &iamv1.Tenant{Id: "tnt_inv", Slug: "invited", DisplayName: "Invited"},
		},
	}, nil
}

func (s *fakeCustomerServer) UpdateTenant(_ context.Context, req *iamv1.UpdateTenantRequest) (*iamv1.UpdateTenantResponse, error) {
	s.mu.Lock()
	s.lastUpdateTeamIn = req
	s.mu.Unlock()
	return &iamv1.UpdateTenantResponse{
		Tenant: &iamv1.Tenant{Id: "tnt_1", Slug: req.GetSlug(), DisplayName: req.GetDisplayName()},
	}, nil
}

func (s *fakeCustomerServer) UpdateTenantMemberRole(_ context.Context, req *iamv1.UpdateTenantMemberRoleRequest) (*iamv1.UpdateTenantMemberRoleResponse, error) {
	s.mu.Lock()
	s.lastMemberRoleIn = req
	s.mu.Unlock()
	return &iamv1.UpdateTenantMemberRoleResponse{
		Member: &iamv1.TenantMember{UserId: req.GetUserId(), Role: req.GetRole()},
	}, nil
}

func (s *fakeCustomerServer) RemoveTenantMember(_ context.Context, req *iamv1.RemoveTenantMemberRequest) (*iamv1.RemoveTenantMemberResponse, error) {
	s.mu.Lock()
	s.lastRemoveUserID = req.GetUserId()
	s.mu.Unlock()
	return &iamv1.RemoveTenantMemberResponse{}, nil
}

func (s *fakeCustomerServer) GetGrantableScopes(_ context.Context, req *iamv1.GetGrantableScopesRequest) (*iamv1.GetGrantableScopesResponse, error) {
	s.mu.Lock()
	s.lastScopesIn = req
	s.mu.Unlock()
	return &iamv1.GetGrantableScopesResponse{Scopes: []string{"iam:self:read", "iam:tenant:read"}}, nil
}

func (s *fakeCustomerServer) GetUnreadCount(_ context.Context, _ *notifv1.GetUnreadCountRequest) (*notifv1.GetUnreadCountResponse, error) {
	return &notifv1.GetUnreadCountResponse{UnreadCount: 7}, nil
}

func (s *fakeCustomerServer) UpdatePreferences(_ context.Context, req *notifv1.UpdatePreferencesRequest) (*notifv1.UpdatePreferencesResponse, error) {
	s.mu.Lock()
	s.lastPrefsSetIn = req
	s.mu.Unlock()
	return &notifv1.UpdatePreferencesResponse{}, nil
}

func (s *fakeCustomerServer) ResetPreferences(_ context.Context, req *notifv1.ResetPreferencesRequest) (*notifv1.ResetPreferencesResponse, error) {
	s.mu.Lock()
	s.lastPrefsResetIn = req
	s.mu.Unlock()
	return &notifv1.ResetPreferencesResponse{}, nil
}

func (s *fakeCustomerServer) GetSiteMeta(_ context.Context, _ *sitev1.GetSiteMetaRequest) (*sitev1.GetSiteMetaResponse, error) {
	return &sitev1.GetSiteMetaResponse{Edition: "oss", DefaultLocale: "en"}, nil
}

func (s *fakeCustomerServer) GetCliCatalog(_ context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
	entries := []*sitev1.CliCatalogEntry{
		{
			Path:    []string{"team", "invite", "accept"},
			Group:   "team",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "Accept a team invitation token",
			Forms:   []string{"memoh team invite accept <token>"},
		},
		{
			Path:    []string{"team", "member-remove"},
			Group:   "team",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "Remove a member from the active team",
			Forms:   []string{"memoh team member-remove <user_id>"},
		},
	}
	path := req.GetPath()
	var matched []*sitev1.CliCatalogEntry
	for _, entry := range entries {
		if len(entry.GetPath()) >= len(path) && slices.Equal(entry.GetPath()[:len(path)], path) {
			matched = append(matched, entry)
		}
	}
	return &sitev1.GetCliCatalogResponse{Entries: matched}, nil
}

func (s *fakeCustomerServer) headers() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAuth, s.lastTenantHdr
}

func newTestServer(t *testing.T, svc *fakeCustomerServer) *httptest.Server {
	t.Helper()
	cs := connect.NewServer()
	iamv1connect.RegisterAuthServiceHandler(cs, svc)
	iamv1connect.RegisterAccountServiceHandler(cs, svc)
	iamv1connect.RegisterTenantServiceHandler(cs, svc)
	iamv1connect.RegisterCredentialServiceHandler(cs, svc)
	notificationsv1connect.RegisterNotificationServiceHandler(cs, svc)
	sitev1connect.RegisterSiteServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.requests.Add(1)
		svc.mu.Lock()
		svc.lastAuth = r.Header.Get("Authorization")
		svc.lastTenantHdr = r.Header.Get(httpkit.DefaultTenantHeader)
		svc.mu.Unlock()
		w.Header().Set("X-Request-ID", "req-"+r.Header.Get(httpkit.DefaultTenantHeader))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestValidateApp(t *testing.T) {
	t.Parallel()

	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	if err := clikit.Validate(app); err != nil {
		t.Fatalf("clikit.Validate(app) failed: %v", err)
	}
	if app.OutputEnv != runtime.EnvOutput {
		t.Fatalf("OutputEnv = %q, want %q", app.OutputEnv, runtime.EnvOutput)
	}
	if app.NoInputEnv != runtime.EnvNoInput {
		t.Fatalf("NoInputEnv = %q, want %q", app.NoInputEnv, runtime.EnvNoInput)
	}
}

func TestManagedCustomerCLI(t *testing.T) {
	t.Parallel()
	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	app := memohcli.NewApp(memohcli.WithBrowserOpener(func(context.Context, string) error {
		t.Fatal("managed process opened a browser")
		return nil
	}))
	input := strings.NewReader("test-token\n")
	app.Stdin, app.Stdout, app.Stderr = input, io.Discard, io.Discard
	env := map[string]string{runtime.EnvNoProfile: "1", runtime.EnvServer: srv.URL}
	app.Getenv = func(key string) string {
		if key == "XDG_CONFIG_HOME" || key == "HOME" {
			t.Fatalf("managed invocation looked up %s", key)
		}
		return env[key]
	}
	for _, args := range []string{
		"profile list", "profile current", "profile show", "profile use work", "profile delete work", "profile rm work",
		"auth login", "auth login --prompt", "auth login --token test-token", "auth set-token --stdin",
		"auth status", "auth logout", "team switch acme --token test-token",
		"auth whoami --profile work --token test-token", "site meta --profile work",
	} {
		err := app.Execute(t.Context(), strings.Fields(args))
		if clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), runtime.EnvNoProfile) {
			t.Fatalf("%s: expected profiles disabled, got %v", args, err)
		}
	}
	if err := app.Execute(t.Context(), []string{"auth", "whoami"}); clikit.ExitCode(err) != clikit.ExitConfig {
		t.Fatalf("missing explicit token: %v", err)
	}
	if svc.requests.Load() != 0 || input.Len() != len("test-token\n") {
		t.Fatal("blocked commands must not start an RPC or read a secret")
	}
	if err := app.Execute(t.Context(), []string{"site", "meta"}); err != nil {
		t.Fatalf("public RPC without credentials: %v", err)
	}
	if auth, team := svc.headers(); svc.requests.Load() != 1 || auth != "" || team != "" {
		t.Fatal("public RPC inherited a token or team")
	}
	env[runtime.EnvToken], env[runtime.EnvTeam] = "mc_pat_env", "tnt_env"
	for _, tc := range []struct{ args, auth, team string }{
		{"auth whoami --server " + srv.URL + " --token mc_pat_flag --team tnt_flag", "Bearer mc_pat_flag", "tnt_flag"},
		{"auth whoami", "Bearer mc_pat_env", "tnt_env"},
		{"site meta", "", "tnt_env"},
	} {
		before := svc.requests.Load()
		if err := app.Execute(t.Context(), strings.Fields(tc.args)); err != nil {
			t.Fatalf("%s: %v", tc.args, err)
		}
		if auth, team := svc.headers(); svc.requests.Load() != before+1 || auth != tc.auth || team != tc.team {
			t.Fatalf("%s: expected one request with the selected credentials and team", tc.args)
		}
	}
}

func TestDeviceLoginSwitchTeamAndExtension(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

	var openedURL string
	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(
		memohcli.WithVersion("2.0.0-test"),
		memohcli.WithPollInterval(time.Millisecond),
		memohcli.WithBrowserOpener(func(_ context.Context, target string) error {
			openedURL = target
			return nil
		}),
		memohcli.WithExtension(func(root *clikit.Command, _ *runtime.Runtime) {
			root.Add(&clikit.Command{
				Name:        "custom-ext",
				Short:       "test extension",
				Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
				Run: func(_ context.Context, inv *clikit.Invocation) error {
					return inv.Print(clikit.Message("ext-ok"))
				},
			})
		}),
	)
	if err := clikit.Validate(app); err != nil {
		t.Fatalf("clikit.Validate(app) failed: %v", err)
	}
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	// 1. Unauthenticated site meta succeeds without credentials.
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "site", "meta", "--json"}); code != clikit.ExitOK {
		t.Fatalf("site meta exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"edition": "oss"`) {
		t.Fatalf("unexpected site meta output: %s", stdout.String())
	}

	// 1b. Auth status before login reports typed JSON bool authenticated=false.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "status", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth status (logged out) exit=%d stderr=%s", code, stderr.String())
	}
	var loggedOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &loggedOut); err != nil {
		t.Fatalf("unmarshal auth status JSON: %v\n%s", err, stdout.String())
	}
	if authVal, ok := loggedOut["authenticated"].(bool); !ok || authVal {
		t.Fatalf("expected boolean authenticated=false, got %T (%v)", loggedOut["authenticated"], loggedOut["authenticated"])
	}

	// 2. Whoami without login exits with ExitConfig (78).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "whoami"}); code != clikit.ExitConfig {
		t.Fatalf("unauthenticated whoami exit=%d, want %d", code, clikit.ExitConfig)
	}
	if !strings.Contains(stderr.String(), "memoh config login") {
		t.Fatalf("missing management login hint: %s", stderr.String())
	}

	// 3. Device flow login opens browser URL, passes --scoped-tenant-id, polls pending -> token, and persists profile.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "login", "--scoped-tenant-id", "tnt_1"}); code != clikit.ExitOK {
		t.Fatalf("auth login exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastStartDeviceIn.GetScopedTenantId() != "tnt_1" {
		t.Fatalf("StartDeviceAuthorization ScopedTenantId = %q, want tnt_1", svc.lastStartDeviceIn.GetScopedTenantId())
	}
	if svc.lastStartDeviceIn.GetClientName() != runtime.AppName {
		t.Fatalf("unexpected device login client: %q", svc.lastStartDeviceIn.GetClientName())
	}
	if openedURL != "https://app.example.test/device?code=BCDF-GHJK" {
		t.Fatalf("openedURL = %q", openedURL)
	}
	if !strings.Contains(stdout.String(), "Alice <alice@example.test>") {
		t.Fatalf("expected subject in login output:\n%s", stdout.String())
	}

	// 3a. Legacy --team-id flag is rejected cleanly (no duplicate alias).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "login", "--team-id", "tnt_1"}); code != clikit.ExitUsage {
		t.Fatalf("legacy --team-id exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}

	// 3b. Auth status after login emits neutral "tenant_id" JSON key (never "team") and supports --fields.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"auth", "status", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth status full JSON exit=%d stderr=%s", code, stderr.String())
	}
	var fullStatus map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &fullStatus); err != nil {
		t.Fatalf("unmarshal full auth status JSON: %v\n%s", err, stdout.String())
	}
	if fullStatus["tenant_id"] != "tnt_1" || fullStatus["authenticated"] != true {
		t.Fatalf("unexpected full auth status JSON: %v", fullStatus)
	}
	if _, hasTeamKey := fullStatus["team"]; hasTeamKey {
		t.Fatalf("auth status JSON must not emit legacy team key: %v", fullStatus)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"auth", "status", "--json", "--fields", "profile,authenticated"}); code != clikit.ExitOK {
		t.Fatalf("auth status (logged in) exit=%d stderr=%s", code, stderr.String())
	}
	var loggedIn map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &loggedIn); err != nil {
		t.Fatalf("unmarshal projected auth status JSON: %v\n%s", err, stdout.String())
	}
	if authVal, ok := loggedIn["authenticated"].(bool); !ok || !authVal {
		t.Fatalf("expected boolean authenticated=true, got %T (%v)", loggedIn["authenticated"], loggedIn["authenticated"])
	}
	if len(loggedIn) != 2 || loggedIn["profile"] != "default" {
		t.Fatalf("expected projected fields {profile, authenticated}, got %v", loggedIn)
	}

	// 4. Switch team by slug and verify subsequent command sends X-Memoh-Tenant-ID header.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "switch", "acme"}); code != clikit.ExitOK {
		t.Fatalf("team switch exit=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"inbox", "unread-count"}); code != clikit.ExitOK {
		t.Fatalf("inbox unread-count exit=%d stderr=%s", code, stderr.String())
	}
	lastAuth, lastTenantHdr := svc.headers()
	if lastAuth != "Bearer mc_pat_test_device_token" || lastTenantHdr != "tnt_1" {
		t.Fatalf("unexpected headers: auth=%q tenant=%q", lastAuth, lastTenantHdr)
	}
	if !strings.Contains(stdout.String(), "7") {
		t.Fatalf("expected unread count 7, got %s", stdout.String())
	}

	// 4b. Switch team paginates across multiple ListMyTenants pages to find teams beyond page 1.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "switch", "beta", "--json"}); code != clikit.ExitOK {
		t.Fatalf("team switch (page 2) exit=%d stderr=%s", code, stderr.String())
	}
	var switchOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &switchOut); err != nil {
		t.Fatalf("unmarshal team switch JSON: %v\n%s", err, stdout.String())
	}
	if switchOut["tenant_id"] != "tnt_2" || switchOut["slug"] != "beta" {
		t.Fatalf("unexpected team switch JSON: %v", switchOut)
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"inbox", "unread-count"}); code != clikit.ExitOK {
		t.Fatalf("inbox unread-count (page 2 team) exit=%d stderr=%s", code, stderr.String())
	}
	_, lastTenantHdr = svc.headers()
	if lastTenantHdr != "tnt_2" {
		t.Fatalf("expected switched tenant header tnt_2, got %q", lastTenantHdr)
	}

	// 4b2. profile {list,current,show} --json and auth status --json all agree on "tenant_id": "tnt_2".
	for _, sub := range [][]string{
		{"auth", "status", "--json"},
		{"profile", "current", "--json"},
		{"profile", "show", "--json"},
		{"profile", "list", "--json"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), sub); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", sub, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"tenant_id": "tnt_2"`) || strings.Contains(stdout.String(), `"team"`) {
			t.Fatalf("%v must emit tenant_id=tnt_2 without legacy team key:\n%s", sub, stdout.String())
		}
	}

	// 4c. Create team requires display_name while keeping slug optional.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "create", "Gamma Labs"}); code != clikit.ExitOK {
		t.Fatalf("team create (auto slug) exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastCreateTeamIn.GetDisplayName() != "Gamma Labs" || svc.lastCreateTeamIn.GetSlug() != "" {
		t.Fatalf("unexpected auto-slug CreateTeam request: %+v", svc.lastCreateTeamIn)
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "create", "Delta Labs", "delta-labs"}); code != clikit.ExitOK {
		t.Fatalf("team create (explicit slug) exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastCreateTeamIn.GetDisplayName() != "Delta Labs" || svc.lastCreateTeamIn.GetSlug() != "delta-labs" {
		t.Fatalf("unexpected explicit-slug CreateTeam request: %+v", svc.lastCreateTeamIn)
	}

	// 4d. Team invite accept binds positional token without colliding with global --token.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--token", "mc_pat_override", "team", "invite", "accept", "inv_secret_tok"}); code != clikit.ExitOK {
		t.Fatalf("team invite accept exit=%d stderr=%s", code, stderr.String())
	}
	lastAuth, _ = svc.headers()
	if lastAuth != "Bearer mc_pat_override" || svc.lastInviteToken != "inv_secret_tok" {
		t.Fatalf("auth=%q inviteToken=%q", lastAuth, svc.lastInviteToken)
	}

	// 5. Route A extension command works.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"custom-ext"}); code != clikit.ExitOK {
		t.Fatalf("custom-ext exit=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "ext-ok" {
		t.Fatalf("unexpected ext output: %q", stdout.String())
	}

	// 6. auth set-token supports --stdin and interactive prompt (with --no-input=false).
	app.Stdin = strings.NewReader("mc_pat_from_stdin\n")
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "set-token", "--stdin"}); code != clikit.ExitOK {
		t.Fatalf("set-token --stdin exit=%d stderr=%s", code, stderr.String())
	}
	lastAuth, _ = svc.headers()
	if lastAuth != "Bearer mc_pat_from_stdin" {
		t.Fatalf("lastAuth = %q, want Bearer mc_pat_from_stdin", lastAuth)
	}
	app.Stdin = strings.NewReader("mc_pat_from_prompt\n")
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--no-input=false", "auth", "set-token"}); code != clikit.ExitOK {
		t.Fatalf("set-token prompt exit=%d stderr=%s", code, stderr.String())
	}
	lastAuth, _ = svc.headers()
	if lastAuth != "Bearer mc_pat_from_prompt" {
		t.Fatalf("lastAuth = %q, want Bearer mc_pat_from_prompt", lastAuth)
	}

	// 7. version prints typed JSON or human message.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"version"}); code != clikit.ExitOK {
		t.Fatalf("version exit=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "memoh 2.0.0-test" {
		t.Fatalf("version text = %q", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"version", "--json", "--compact"}); code != clikit.ExitOK {
		t.Fatalf("version --json exit=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `{"name":"memoh","version":"2.0.0-test"}` {
		t.Fatalf("version json = %q", stdout.String())
	}

	// 8. auth logout prints typed JSON and clears stored credentials.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"auth", "logout", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth logout exit=%d stderr=%s", code, stderr.String())
	}
	var logoutOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &logoutOut); err != nil {
		t.Fatalf("unmarshal auth logout JSON: %v\n%s", err, stdout.String())
	}
	if signedOut, ok := logoutOut["signed_out"].(bool); !ok || !signedOut {
		t.Fatalf("expected signed_out=true bool, got %v", logoutOut)
	}
}

func TestSchemaDryRunNoInputAndFields(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Stdin = strings.NewReader("")
	app.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	// 1. Built-in schema index lists commands with annotations.
	if code := app.Run(t.Context(), []string{"schema"}); code != clikit.ExitOK {
		t.Fatalf("schema exit=%d stderr=%s", code, stderr.String())
	}
	var idx clikit.SchemaIndex
	if err := json.Unmarshal(stdout.Bytes(), &idx); err != nil {
		t.Fatalf("unmarshal schema index: %v\n%s", err, stdout.String())
	}
	if idx.Name != runtime.AppName || len(idx.Commands) == 0 {
		t.Fatalf("unexpected schema index: %+v", idx)
	}

	// 2. --describe on team invite accept shows positional token arg and supports_dry_run without colliding with --token.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--token", "mc_pat_test", "team", "invite", "accept", "--describe"}); code != clikit.ExitOK {
		t.Fatalf("describe exit=%d stderr=%s", code, stderr.String())
	}
	var cmdSchema clikit.CommandSchema
	if err := json.Unmarshal(stdout.Bytes(), &cmdSchema); err != nil {
		t.Fatalf("unmarshal command schema: %v\n%s", err, stdout.String())
	}
	if !cmdSchema.Annotations.SupportsDryRun || !cmdSchema.Annotations.RequiresAuth || !cmdSchema.Annotations.Idempotent {
		t.Fatalf("unexpected team invite accept annotations: %+v", cmdSchema.Annotations)
	}
	if len(cmdSchema.Args) != 1 || cmdSchema.Args[0].Name != "token" || !cmdSchema.Args[0].Required {
		t.Fatalf("unexpected team invite accept args: %+v", cmdSchema.Args)
	}

	// 3. --dry-run on write command previews request without calling the server.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "team", "create", "Preview Lab", "preview-lab", "--dry-run", "--json"}); code != clikit.ExitOK {
		t.Fatalf("team create --dry-run exit=%d stderr=%s", code, stderr.String())
	}
	if svc.createTeamCalls.Load() != 0 {
		t.Fatalf("expected 0 CreateTeam RPCs during --dry-run, got %d", svc.createTeamCalls.Load())
	}
	var dryRun clikit.DryRunResult
	if err := json.Unmarshal(stdout.Bytes(), &dryRun); err != nil {
		t.Fatalf("unmarshal dry-run JSON: %v\n%s", err, stdout.String())
	}
	var dryReq map[string]any
	if err := json.Unmarshal([]byte(dryRun.Request), &dryReq); err != nil {
		t.Fatalf("unmarshal dry-run request JSON: %v\n%s", err, string(dryRun.Request))
	}
	if !dryRun.DryRun || dryReq["display_name"] != "Preview Lab" || dryReq["slug"] != "preview-lab" {
		t.Fatalf("unexpected dry-run result: %+v (%v)", dryRun, dryReq)
	}

	// 4. --no-input fails fast on interactive commands with ExitUsage and hint.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--no-input", "--json", "auth", "set-token"}); code != clikit.ExitUsage {
		t.Fatalf("set-token --no-input exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"hint"`) {
		t.Fatalf("expected hint on --no-input failure:\n%s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--no-input", "--json", "auth", "login", "--prompt"}); code != clikit.ExitUsage {
		t.Fatalf("auth login --prompt --no-input exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}

	// 5. --fields projects site meta JSON output.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "site", "meta", "--json", "--fields", "edition"}); code != clikit.ExitOK {
		t.Fatalf("site meta --fields exit=%d stderr=%s", code, stderr.String())
	}
	var projected map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &projected); err != nil {
		t.Fatalf("unmarshal projected site meta: %v\n%s", err, stdout.String())
	}
	if len(projected) != 1 || projected["edition"] != "oss" {
		t.Fatalf("unexpected projected site meta: %v", projected)
	}
}

func TestConcurrentInvocationsRaceSafe(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = io.Discard
	app.Stderr = io.Discard
	app.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tenantID := fmt.Sprintf("tnt_%02d", idx)
			tok := fmt.Sprintf("mc_pat_%02d", idx)
			var args []string
			switch idx % 4 {
			case 0:
				args = []string{"--server", srv.URL, "site", "meta", "--json"}
			case 1:
				args = []string{"--server", srv.URL, "--token", tok, "--team", tenantID, "inbox", "unread", "--json"}
			case 2:
				args = []string{"--server", srv.URL, "--token", tok, "--team", tenantID, "auth", "whoami", "--json"}
			default:
				args = []string{"version", "--json"}
			}
			if err := app.Execute(t.Context(), args); err != nil {
				errs <- fmt.Errorf("worker %d (%v): %w", idx, args, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent invocation failed: %v", err)
	}
}

func TestPromptLoginAndPerInvocationResponseMeta(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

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

	// Interactive --prompt flow (email + password + MFA) mints a PAT and forwards --scoped-tenant-id when --no-input=false.
	app.Stdin = strings.NewReader("alice@example.test\ns3cret\n123456\n")
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--no-input=false", "auth", "login", "--prompt", "--scoped-tenant-id", "tnt_1", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth login --prompt exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastCreatePATIn.GetScopedTenantId() != "tnt_1" {
		t.Fatalf("CreatePersonalAccessToken ScopedTenantId = %q, want tnt_1", svc.lastCreatePATIn.GetScopedTenantId())
	}
	var loginOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &loginOut); err != nil {
		t.Fatalf("unmarshal prompt login JSON: %v\n%s", err, stdout.String())
	}
	if loginOut["token_id"] != "pat_prompt_1" || loginOut["subject"] != "Alice <alice@example.test>" {
		t.Fatalf("unexpected prompt login JSON: %v", loginOut)
	}

	// Failed RPC surfaces per-invocation X-Request-ID in JSON error envelope.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--token", "mc_pat_bad", "--team", "tnt_err", "auth", "whoami", "--json"}); code != clikit.ExitNoPerm {
		t.Fatalf("whoami bad token exit=%d, want %d; stderr=%s", code, clikit.ExitNoPerm, stderr.String())
	}
	var errEnv map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &errEnv); err != nil {
		t.Fatalf("unmarshal error envelope: %v\n%s", err, stderr.String())
	}
	if errEnv["error"].RequestID != "req-tnt_err" || errEnv["error"].Code != "unauthenticated" {
		t.Fatalf("unexpected error envelope: %+v", errEnv["error"])
	}

	// Valid whoami surfaces universal user handle in both JSON and text output.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--token", "mc_pat_good", "auth", "whoami", "--json"}); code != clikit.ExitOK {
		t.Fatalf("whoami json exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"handle":"alice"`) && !strings.Contains(stdout.String(), `"handle": "alice"`) {
		t.Fatalf("whoami JSON missing handle: %s", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--token", "mc_pat_good", "auth", "whoami"}); code != clikit.ExitOK {
		t.Fatalf("whoami text exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "alice") {
		t.Fatalf("whoami text missing handle: %s", stdout.String())
	}
}

func TestCrossServerNonClobberingLoginAndProfileCommands(t *testing.T) {
	t.Parallel()

	svc1 := &fakeCustomerServer{}
	srv1 := newTestServer(t, svc1)
	svc2 := &fakeCustomerServer{}
	srv2 := newTestServer(t, svc2)
	xdgDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(
		memohcli.WithVersion("2.0.0-test"),
		memohcli.WithPollInterval(time.Millisecond),
		memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
	)
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	// 1. First login targeting srv1 saves under "default".
	if code := app.Run(t.Context(), []string{"--server", srv1.URL, "auth", "login", "--json"}); code != clikit.ExitOK {
		t.Fatalf("login srv1 exit=%d stderr=%s", code, stderr.String())
	}
	var firstLogin map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &firstLogin); err != nil {
		t.Fatalf("unmarshal srv1 login: %v", err)
	}
	if firstLogin["profile"] != clikit.DefaultProfile {
		t.Fatalf("first login profile = %v, want %q", firstLogin["profile"], clikit.DefaultProfile)
	}

	// 2. Second login targeting a DIFFERENT server without --profile does NOT clobber "default".
	const secondSecret = "mc_pat_second_server_secret"
	stdout.Reset()
	stderr.Reset()
	app.Stdin = strings.NewReader(secondSecret + "\n")
	if code := app.Run(t.Context(), []string{"--server", srv2.URL, "auth", "set-token", "--stdin", "--json"}); code != clikit.ExitOK {
		t.Fatalf("set-token srv2 exit=%d stderr=%s", code, stderr.String())
	}
	var secondLogin map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &secondLogin); err != nil {
		t.Fatalf("unmarshal srv2 set-token: %v", err)
	}
	secondProfile, _ := secondLogin["profile"].(string)
	if secondProfile == "" || secondProfile == clikit.DefaultProfile {
		t.Fatalf("expected non-default profile for second server, got %q", secondProfile)
	}

	// 3. profile list shows both profiles with has_token=true and NEVER exposes plaintext tokens.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "list", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile list exit=%d stderr=%s", code, stderr.String())
	}
	listRaw := stdout.String()
	if strings.Contains(listRaw, secondSecret) || strings.Contains(listRaw, "mc_pat_test_device_token") {
		t.Fatalf("profile list leaked plaintext token:\n%s", listRaw)
	}
	var listRes clikit.ProfileListResult
	if err := json.Unmarshal(stdout.Bytes(), &listRes); err != nil {
		t.Fatalf("unmarshal profile list: %v\n%s", err, listRaw)
	}
	if len(listRes.Items) != 2 || listRes.CurrentProfile != secondProfile {
		t.Fatalf("unexpected profile list: current=%q items=%+v", listRes.CurrentProfile, listRes.Items)
	}

	// 4. profile show default confirms default still points to srv1.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "show", clikit.DefaultProfile, "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile show default exit=%d stderr=%s", code, stderr.String())
	}
	var defSummary clikit.ProfileSummary
	if err := json.Unmarshal(stdout.Bytes(), &defSummary); err != nil {
		t.Fatalf("unmarshal default summary: %v", err)
	}
	if defSummary.Server != srv1.URL || !defSummary.HasToken {
		t.Fatalf("default profile was clobbered: %+v", defSummary)
	}

	// 5. profile use default switches active profile, profile current reports it, profile delete removes second.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "use", clikit.DefaultProfile}); code != clikit.ExitOK {
		t.Fatalf("profile use default exit=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "current", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile current exit=%d stderr=%s", code, stderr.String())
	}
	var curRes clikit.ProfileCurrentResult
	if err := json.Unmarshal(stdout.Bytes(), &curRes); err != nil {
		t.Fatalf("unmarshal profile current: %v", err)
	}
	if curRes.Profile != clikit.DefaultProfile || curRes.Server != srv1.URL || !curRes.HasToken {
		t.Fatalf("unexpected profile current: %+v", curRes)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "delete", secondProfile, "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile delete exit=%d stderr=%s", code, stderr.String())
	}
	var delRes clikit.ProfileDeleteResult
	if err := json.Unmarshal(stdout.Bytes(), &delRes); err != nil {
		t.Fatalf("unmarshal profile delete: %v", err)
	}
	if delRes.Deleted != secondProfile {
		t.Fatalf("unexpected profile delete result: %+v", delRes)
	}
}

func TestOSSMachineCallableRPCs(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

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
	base := []string{"--server", srv.URL, "--token", "mc_pat_test"}

	// 1. token scopes & team-key scopes send the right CredentialKind.
	if code := app.Run(t.Context(), append(base, "token", "scopes", "--scoped-tenant-id", "tnt_1", "--json")); code != clikit.ExitOK {
		t.Fatalf("token scopes exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastScopesIn.GetKind() != iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN || svc.lastScopesIn.GetScopedTenantId() != "tnt_1" {
		t.Fatalf("unexpected token scopes req: %+v", svc.lastScopesIn)
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "team-key", "scopes", "--json")); code != clikit.ExitOK {
		t.Fatalf("team-key scopes exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastScopesIn.GetKind() != iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY {
		t.Fatalf("unexpected team-key scopes req: %+v", svc.lastScopesIn)
	}

	// 2. team update, member-role (and alias), member-remove (and alias).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "team", "update", "--display-name", "Renamed", "--slug", "renamed")); code != clikit.ExitOK {
		t.Fatalf("team update exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastUpdateTeamIn.GetDisplayName() != "Renamed" || svc.lastUpdateTeamIn.GetSlug() != "renamed" {
		t.Fatalf("unexpected UpdateTeam req: %+v", svc.lastUpdateTeamIn)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "team", "set-member-role", "usr_2", "admin")); code != clikit.ExitOK {
		t.Fatalf("team set-member-role exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastMemberRoleIn.GetUserId() != "usr_2" || svc.lastMemberRoleIn.GetRole() != "admin" {
		t.Fatalf("unexpected UpdateTeamMemberRole req: %+v", svc.lastMemberRoleIn)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "team", "remove-member", "usr_2")); code != clikit.ExitOK {
		t.Fatalf("team remove-member exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastRemoveUserID != "usr_2" {
		t.Fatalf("lastRemoveUserID = %q, want usr_2", svc.lastRemoveUserID)
	}

	// 3. inbox prefs-set (alias set-prefs) and prefs-reset (alias reset-prefs).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "inbox", "set-prefs", "--scope-tenant-id", "tnt_1")); code != clikit.ExitOK {
		t.Fatalf("inbox set-prefs exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastPrefsSetIn.GetScopeTenantId() != "tnt_1" {
		t.Fatalf("unexpected UpdatePreferences req: %+v", svc.lastPrefsSetIn)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "inbox", "reset-prefs", "security")); code != clikit.ExitOK {
		t.Fatalf("inbox reset-prefs exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastPrefsResetIn.GetCategory() != "security" {
		t.Fatalf("unexpected ResetPreferences req: %+v", svc.lastPrefsResetIn)
	}

	// 4. Schema annotations check on destructive & read-only new commands.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), append(base, "team", "member-remove", "--describe")); code != clikit.ExitOK {
		t.Fatalf("describe team member-remove exit=%d stderr=%s", code, stderr.String())
	}
	var rmSchema clikit.CommandSchema
	if err := json.Unmarshal(stdout.Bytes(), &rmSchema); err != nil {
		t.Fatalf("unmarshal member-remove schema: %v", err)
	}
	if !rmSchema.Annotations.Destructive || !rmSchema.Annotations.RequiresAuth || !rmSchema.Annotations.SupportsDryRun {
		t.Fatalf("unexpected member-remove annotations: %+v", rmSchema.Annotations)
	}
}

func TestAuthLoginStaticTokenPersistsTeam(t *testing.T) {
	t.Parallel()

	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	xdgDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Stdin = strings.NewReader("")
	app.Getenv = func(key string) string {
		if key == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	}

	// 1. auth login --token <PAT> --team <tnt_...> persists tenant_id and subsequent team get sends X-Memoh-Tenant-ID.
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--team", "tnt_2", "auth", "login", "--token", "mc_pat_static_1", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth login --token --team exit=%d stderr=%s", code, stderr.String())
	}
	var loginOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &loginOut); err != nil {
		t.Fatalf("unmarshal bind token JSON: %v\n%s", err, stdout.String())
	}
	if loginOut["tenant_id"] != "tnt_2" {
		t.Fatalf("expected tenant_id=tnt_2 in login output, got %v", loginOut)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "get", "--json"}); code != clikit.ExitOK {
		t.Fatalf("team get after static token login exit=%d stderr=%s", code, stderr.String())
	}
	lastAuth, lastTenant := svc.headers()
	if lastAuth != "Bearer mc_pat_static_1" || lastTenant != "tnt_2" {
		t.Fatalf("team get headers = (%q, %q), want (Bearer mc_pat_static_1, tnt_2)", lastAuth, lastTenant)
	}

	// 2. auth set-token --team <slug> resolves slug to canonical tenant_id and persists it.
	stdout.Reset()
	stderr.Reset()
	app.Stdin = strings.NewReader("mc_pat_static_2\n")
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--team", "acme", "auth", "set-token", "--stdin", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth set-token --team acme exit=%d stderr=%s", code, stderr.String())
	}
	var setOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &setOut); err != nil {
		t.Fatalf("unmarshal set-token JSON: %v\n%s", err, stdout.String())
	}
	if setOut["tenant_id"] != "tnt_1" {
		t.Fatalf("expected resolved tenant_id=tnt_1, got %v", setOut)
	}

	// 3. Unknown --team fails closed without overwriting stored profile.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "--team", "tnt_unknown", "auth", "login", "--token", "mc_pat_static_3"}); code != clikit.ExitUsage {
		t.Fatalf("unknown --team exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"auth", "status", "--json"}); code != clikit.ExitOK {
		t.Fatalf("auth status exit=%d stderr=%s", code, stderr.String())
	}
	var statusOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &statusOut); err != nil {
		t.Fatalf("unmarshal auth status JSON: %v", err)
	}
	if statusOut["tenant_id"] != "tnt_1" {
		t.Fatalf("failed login must not overwrite tenant_id: got %v", statusOut)
	}
}
