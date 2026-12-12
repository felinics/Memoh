package memohcli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type fakeCustomerServer struct {
	iamv1connect.UnimplementedAuthServiceHandler
	iamv1connect.UnimplementedAccountServiceHandler
	iamv1connect.UnimplementedTeamServiceHandler
	iamv1connect.UnimplementedCredentialServiceHandler
	notificationsv1connect.UnimplementedNotificationServiceHandler
	sitev1connect.UnimplementedSiteServiceHandler

	polls            atomic.Int32
	lastAuth         string
	lastTeamHdr      string
	lastCreateTeamIn *iamv1.CreateTeamRequest
}

func (s *fakeCustomerServer) StartDeviceAuthorization(_ context.Context, _ *iamv1.StartDeviceAuthorizationRequest) (*iamv1.StartDeviceAuthorizationResponse, error) {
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
		Pat:         &iamv1.PersonalAccessToken{Id: "pat_1", Name: "memoh-cli"},
	}, nil
}

func (s *fakeCustomerServer) GetMe(_ context.Context, _ *iamv1.GetMeRequest) (*iamv1.GetMeResponse, error) {
	return &iamv1.GetMeResponse{
		User: &iamv1.User{Id: "usr_1", Email: "alice@example.test", DisplayName: "Alice"},
	}, nil
}

func (s *fakeCustomerServer) ListMyTeams(_ context.Context, req *iamv1.ListMyTeamsRequest) (*iamv1.ListMyTeamsResponse, error) {
	if req.GetPageToken() == "page-2" {
		return &iamv1.ListMyTeamsResponse{
			Items: []*iamv1.TeamMembership{
				{Team: &iamv1.Team{Id: "team_2", Slug: "beta", DisplayName: "Beta"}},
			},
		}, nil
	}
	return &iamv1.ListMyTeamsResponse{
		Items: []*iamv1.TeamMembership{
			{Team: &iamv1.Team{Id: "team_1", Slug: "acme", DisplayName: "Acme"}},
		},
		NextPageToken: "page-2",
	}, nil
}

func (s *fakeCustomerServer) CreateTeam(_ context.Context, req *iamv1.CreateTeamRequest) (*iamv1.CreateTeamResponse, error) {
	s.lastCreateTeamIn = req
	slug := req.GetSlug()
	if slug == "" {
		slug = "auto-generated-123456"
	}
	return &iamv1.CreateTeamResponse{
		Membership: &iamv1.TeamMembership{
			Team: &iamv1.Team{Id: "team_new", Slug: slug, DisplayName: req.GetDisplayName()},
		},
	}, nil
}

func (s *fakeCustomerServer) GetUnreadCount(_ context.Context, _ *notifv1.GetUnreadCountRequest) (*notifv1.GetUnreadCountResponse, error) {
	return &notifv1.GetUnreadCountResponse{UnreadCount: 7}, nil
}

func (s *fakeCustomerServer) GetSiteMeta(_ context.Context, _ *sitev1.GetSiteMetaRequest) (*sitev1.GetSiteMetaResponse, error) {
	return &sitev1.GetSiteMetaResponse{Edition: "oss", DefaultLocale: "en"}, nil
}

func newTestServer(t *testing.T, svc *fakeCustomerServer) *httptest.Server {
	t.Helper()
	cs := connect.NewServer()
	iamv1connect.RegisterAuthServiceHandler(cs, svc)
	iamv1connect.RegisterAccountServiceHandler(cs, svc)
	iamv1connect.RegisterTeamServiceHandler(cs, svc)
	iamv1connect.RegisterCredentialServiceHandler(cs, svc)
	notificationsv1connect.RegisterNotificationServiceHandler(cs, svc)
	sitev1connect.RegisterSiteServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.lastAuth = r.Header.Get("Authorization")
		svc.lastTeamHdr = r.Header.Get(httpkit.DefaultTeamHeader)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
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
		memohcli.WithExtension(func(root *clikit.Command, _ *memohcli.Runtime) {
			root.Add(&clikit.Command{
				Name:  "custom-ext",
				Short: "test extension",
				Args:  clikit.NoArgs,
				Run: func(_ context.Context, inv *clikit.Invocation) error {
					return inv.Print(clikit.Message("ext-ok"))
				},
			})
		}),
	)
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

	// 2. Whoami without login exits with ExitConfig (78).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "whoami"}); code != clikit.ExitConfig {
		t.Fatalf("unauthenticated whoami exit=%d, want %d", code, clikit.ExitConfig)
	}

	// 3. Device flow login opens browser URL, polls pending -> token, and persists profile.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "login"}); code != clikit.ExitOK {
		t.Fatalf("auth login exit=%d stderr=%s", code, stderr.String())
	}
	if openedURL != "https://app.example.test/device?code=BCDF-GHJK" {
		t.Fatalf("openedURL = %q", openedURL)
	}
	if !strings.Contains(stdout.String(), "Alice <alice@example.test>") {
		t.Fatalf("expected subject in login output:\n%s", stdout.String())
	}

	// 4. Switch team by slug and verify subsequent command sends X-Memoh-Team-ID header.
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
	if svc.lastAuth != "Bearer mc_pat_test_device_token" || svc.lastTeamHdr != "team_1" {
		t.Fatalf("unexpected headers: auth=%q team=%q", svc.lastAuth, svc.lastTeamHdr)
	}
	if !strings.Contains(stdout.String(), "7") {
		t.Fatalf("expected unread count 7, got %s", stdout.String())
	}

	// 4b. Switch team paginates across multiple ListMyTeams pages to find teams beyond page 1.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"team", "switch", "beta"}); code != clikit.ExitOK {
		t.Fatalf("team switch (page 2) exit=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"inbox", "unread-count"}); code != clikit.ExitOK {
		t.Fatalf("inbox unread-count (page 2 team) exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastTeamHdr != "team_2" {
		t.Fatalf("expected switched team header team_2, got %q", svc.lastTeamHdr)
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

	// 5. Route A extension command works.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"custom-ext"}); code != clikit.ExitOK {
		t.Fatalf("custom-ext exit=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "ext-ok" {
		t.Fatalf("unexpected ext output: %q", stdout.String())
	}

	// 6. auth set-token supports --stdin and interactive prompt without exposing token on argv.
	app.Stdin = strings.NewReader("mc_pat_from_stdin\n")
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "set-token", "--stdin"}); code != clikit.ExitOK {
		t.Fatalf("set-token --stdin exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastAuth != "Bearer mc_pat_from_stdin" {
		t.Fatalf("lastAuth = %q, want Bearer mc_pat_from_stdin", svc.lastAuth)
	}
	app.Stdin = strings.NewReader("mc_pat_from_prompt\n")
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"--server", srv.URL, "auth", "set-token"}); code != clikit.ExitOK {
		t.Fatalf("set-token prompt exit=%d stderr=%s", code, stderr.String())
	}
	if svc.lastAuth != "Bearer mc_pat_from_prompt" {
		t.Fatalf("lastAuth = %q, want Bearer mc_pat_from_prompt", svc.lastAuth)
	}
}
