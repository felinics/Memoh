package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/tools/devsim/simlib"
)

type mockOSSBackend struct {
	mu               sync.Mutex
	userID           string
	tenantID         string
	userEmail        string
	sessionCookieVal string
	narrowPAT        string
	singleTenant     bool
	opInAppEnabled   bool
}

type mockAuthHandler struct {
	iamv1connect.UnimplementedAuthServiceHandler
	m *mockOSSBackend
}

type mockAccountHandler struct {
	iamv1connect.UnimplementedAccountServiceHandler
	m *mockOSSBackend
}

type mockTenantHandler struct {
	iamv1connect.UnimplementedTenantServiceHandler
	m *mockOSSBackend
}

type mockCredHandler struct {
	iamv1connect.UnimplementedCredentialServiceHandler
	m *mockOSSBackend
}

type mockNotifHandler struct {
	notificationsv1connect.UnimplementedNotificationServiceHandler
	m *mockOSSBackend
}

type mockEdgeAuthenticator struct {
	fn func(r *http.Request) (authctx.AuthContext, error)
}

func (a mockEdgeAuthenticator) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	ac, err := a.fn(r)
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	return httpkit.AuthResult{Context: ac}, nil
}

func newMockOSSBackend() *mockOSSBackend {
	return &mockOSSBackend{
		userID:           iampub.UserIDFromUUID(seedlib.FounderUserID).String(),
		tenantID:         iampub.TenantIDFromUUID(seedlib.DevTenantID).String(),
		userEmail:        seedlib.FounderEmail,
		sessionCookieVal: seedlib.DeriveDevSessionSecret("customer-founder").Plaintext,
		narrowPAT:        "mc_pat_live_mocknarrowtoken",
		opInAppEnabled:   true,
	}
}

func (m *mockOSSBackend) requireCustomerSessionCtx(ctx context.Context) error {
	ac, ok := authctx.FromContext(ctx)
	if ok && ac.Plane == authctx.PlaneCustomer && ac.CredentialKind == authctx.CredentialSession {
		return nil
	}
	return apperr.New(apperr.KindUnauthenticated, iampub.CodeSessionNotFound, "missing customer session cookie")
}

func (m *mockOSSBackend) publicHandler(t *testing.T) http.Handler {
	t.Helper()
	srv := connect.NewServer()
	iamv1connect.RegisterAuthServiceHandler(srv, mockAuthHandler{m: m})
	iamv1connect.RegisterAccountServiceHandler(srv, mockAccountHandler{m: m})
	iamv1connect.RegisterTenantServiceHandler(srv, mockTenantHandler{m: m})
	iamv1connect.RegisterCredentialServiceHandler(srv, mockCredHandler{m: m})
	notificationsv1connect.RegisterNotificationServiceHandler(srv, mockNotifHandler{m: m})

	subMux := http.NewServeMux()
	connecthttp.Mount(subMux, srv)

	rt := httpkit.NewRouter()
	procsByPrefix := make(map[string][]string)
	for spec := range srv.Specs() {
		if idx := strings.LastIndexByte(spec.Procedure, '/'); idx > 0 {
			prefix := spec.Procedure[:idx+1]
			procsByPrefix[prefix] = append(procsByPrefix[prefix], spec.Procedure)
		}
	}
	for _, prefix := range slices.Sorted(maps.Keys(procsByPrefix)) {
		rt.MountConnectProcedures(prefix, procsByPrefix[prefix], subMux)
	}

	telCfg := telemetry.DefaultConfig("devsim-mock-public")
	telCfg.Environment = "local"
	telRT, err := telemetry.SetupWithWriter(t.Context(), io.Discard, telCfg)
	if err != nil {
		t.Fatalf("telemetry.SetupWithWriter: %v", err)
	}
	t.Cleanup(func() { _ = telRT.Shutdown(context.WithoutCancel(t.Context())) })

	authn := mockEdgeAuthenticator{fn: func(r *http.Request) (authctx.AuthContext, error) {
		if strings.Contains(r.Header.Get(httpkit.HeaderCookie), iampub.LocalSessionCookieName+"="+m.sessionCookieVal) {
			return authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        seedlib.FounderUserID,
			}, nil
		}
		if r.Header.Get(httpkit.HeaderAuthorization) == "Bearer "+m.narrowPAT {
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        seedlib.FounderUserID,
			}, nil
		}
		return authctx.AuthContext{}, nil
	}}
	return httpkit.EdgeMiddleware(
		rt,
		httpkit.EdgeConfig{TrustedOrigins: []string{simlib.DefaultOrigin}},
		authn,
		nil,
		otelhttp.WithTracerProvider(telRT.TracerProvider()),
	)
}

func (mockAuthHandler) SendEmailOTP(ctx context.Context, _ *iamv1.SendEmailOTPRequest) (*iamv1.SendEmailOTPResponse, error) {
	return nil, rpckit.ToConnectError(ctx, apperr.New(apperr.KindPrecondition, iampub.CodeEmailDeliveryUnavailable, "outbound email delivery is not configured"))
}

func (h mockAccountHandler) GetMe(ctx context.Context, _ *iamv1.GetMeRequest) (*iamv1.GetMeResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.GetMeResponse{
		User: &iamv1.User{Id: h.m.userID, Email: h.m.userEmail, DisplayName: seedlib.FounderName, Status: string(iampub.UserActive)},
	}, nil
}

func (h mockAccountHandler) UpdateMyProfile(ctx context.Context, req *iamv1.UpdateMyProfileRequest) (*iamv1.UpdateMyProfileResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	if err := rpckit.ValidateProtoMessage(req); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.UpdateMyProfileResponse{}, nil
}

func (h mockTenantHandler) ListMyTenants(ctx context.Context, _ *iamv1.ListMyTenantsRequest) (*iamv1.ListMyTenantsResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.ListMyTenantsResponse{
		Items: []*iamv1.TenantMembership{{
			Tenant: &iamv1.Tenant{Id: h.m.tenantID, Slug: seedlib.DevTenantSlug, DisplayName: seedlib.DevTenantName, Status: string(iampub.TenantActive)},
			Member: &iamv1.TenantMember{TenantId: h.m.tenantID, UserId: h.m.userID, Role: string(iampub.RoleOwner)},
		}},
	}, nil
}

func (h mockTenantHandler) CreateTenant(ctx context.Context, req *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	if h.m.singleTenant {
		return nil, rpckit.ToConnectError(ctx, apperr.New(apperr.KindPrecondition, iampub.CodeSingleTenantMode, "tenant creation is disabled in single_tenant mode"))
	}
	newID := iampub.TenantIDFromUUID(uuid.NewV7()).String()
	return &iamv1.CreateTenantResponse{
		Membership: &iamv1.TenantMembership{
			Tenant: &iamv1.Tenant{Id: newID, Slug: req.GetSlug(), DisplayName: req.GetDisplayName(), Status: string(iampub.TenantActive)},
			Member: &iamv1.TenantMember{TenantId: newID, UserId: h.m.userID, Role: string(iampub.RoleOwner)},
		},
	}, nil
}

func (h mockTenantHandler) GetCurrentTenant(ctx context.Context, _ *iamv1.GetCurrentTenantRequest) (*iamv1.GetCurrentTenantResponse, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok || (ac.CredentialKind != authctx.CredentialSession && ac.CredentialKind != authctx.CredentialPAT) {
		return nil, rpckit.ToConnectError(ctx, apperr.New(apperr.KindUnauthenticated, iampub.CodeSessionNotFound, "missing customer credential"))
	}
	return &iamv1.GetCurrentTenantResponse{
		Tenant:      &iamv1.Tenant{Id: h.m.tenantID, Slug: seedlib.DevTenantSlug, DisplayName: seedlib.DevTenantName, Status: string(iampub.TenantActive)},
		MyRole:      string(iampub.RoleOwner),
		Permissions: []string{string(iampub.PermTenantRead), string(iampub.PermInvitationManage)},
	}, nil
}

func (h mockTenantHandler) ListTenantMembers(ctx context.Context, req *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	if _, err := pagination.ValidatePageSize(req.GetPageSize(), pagination.DefaultPageSize, pagination.MaxPageSize); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.ListTenantMembersResponse{
		Items: []*iamv1.TenantMember{{
			TenantId:    h.m.tenantID,
			UserId:      h.m.userID,
			Role:        string(iampub.RoleOwner),
			Email:       h.m.userEmail,
			DisplayName: seedlib.FounderName,
			UserStatus:  string(iampub.UserActive),
		}},
	}, nil
}

func (h mockTenantHandler) CreateTenantInvitation(ctx context.Context, _ *iamv1.CreateTenantInvitationRequest) (*iamv1.CreateTenantInvitationResponse, error) {
	if ac, ok := authctx.FromContext(ctx); ok && ac.CredentialKind == authctx.CredentialPAT {
		return nil, rpckit.ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, "auth.forbidden", "narrow pat denied"))
	}
	return nil, rpckit.ToConnectError(ctx, apperr.New(apperr.KindPrecondition, iampub.CodeEmailDeliveryUnavailable, "outbound email delivery is not configured"))
}

func (h mockCredHandler) CreatePersonalAccessToken(ctx context.Context, req *iamv1.CreatePersonalAccessTokenRequest) (*iamv1.CreatePersonalAccessTokenResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.CreatePersonalAccessTokenResponse{
		Token:    &iamv1.PersonalAccessToken{Id: iampub.NewPersonalAccessTokenID().String(), Scopes: req.GetScopes(), ScopedTenantId: req.GetScopedTenantId()},
		RawToken: h.m.narrowPAT,
	}, nil
}

func (h mockCredHandler) RevokePersonalAccessToken(ctx context.Context, _ *iamv1.RevokePersonalAccessTokenRequest) (*iamv1.RevokePersonalAccessTokenResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &iamv1.RevokePersonalAccessTokenResponse{}, nil
}

func (h mockNotifHandler) GetPreferences(ctx context.Context, _ *notifv1.GetPreferencesRequest) (*notifv1.GetPreferencesResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &notifv1.GetPreferencesResponse{Preferences: h.preferencesSnapshot()}, nil
}

func (h mockNotifHandler) UpdatePreferences(ctx context.Context, req *notifv1.UpdatePreferencesRequest) (*notifv1.UpdatePreferencesResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	for i, p := range req.GetPatches() {
		prefix := fmt.Sprintf("patches[%d]", i)
		if p.GetCategory() == string(notifpub.CategorySecurity) {
			return nil, rpckit.ToConnectError(ctx, apperr.FieldError(
				notifpub.CodeMandatoryCategory,
				"required notification categories cannot be modified",
				prefix+".category",
				apperr.ViolationNotAllowed,
				"required notification categories cannot be modified",
			))
		}
		if p.GetChannel() != string(notifpub.ChannelInApp) {
			return nil, rpckit.ToConnectError(ctx, apperr.FieldError(
				notifpub.CodeInvalidInput,
				"unsupported notification preference channel",
				prefix+".channel",
				apperr.ViolationNotAllowed,
				"must be a supported notification preference channel",
			))
		}
		if p.GetCategory() == string(notifpub.CategoryOperational) {
			if act, ok := p.GetAction().(*notifv1.ChannelPreferencePatch_Enabled); ok {
				h.m.mu.Lock()
				h.m.opInAppEnabled = act.Enabled
				h.m.mu.Unlock()
			}
		}
	}
	return &notifv1.UpdatePreferencesResponse{Preferences: h.preferencesSnapshot()}, nil
}

func (h mockNotifHandler) ResetPreferences(ctx context.Context, _ *notifv1.ResetPreferencesRequest) (*notifv1.ResetPreferencesResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	h.m.mu.Lock()
	h.m.opInAppEnabled = true
	h.m.mu.Unlock()
	return &notifv1.ResetPreferencesResponse{Preferences: h.preferencesSnapshot()}, nil
}

func (h mockNotifHandler) ListInboxItems(ctx context.Context, _ *notifv1.ListInboxItemsRequest) (*notifv1.ListInboxItemsResponse, error) {
	if err := h.m.requireCustomerSessionCtx(ctx); err != nil {
		return nil, rpckit.ToConnectError(ctx, err)
	}
	return &notifv1.ListInboxItemsResponse{
		Items: []*notifv1.InboxItem{{
			Id:       notifpub.InboxItemIDFromUUID(uuid.NewV7()).String(),
			Category: string(notifpub.CategorySystem),
			Severity: notifv1.Severity_SEVERITY_INFO,
			Title:    "Instance Provisioned",
			Body:     "Your self-hosted instance is ready.",
		}},
	}, nil
}

func (h mockNotifHandler) preferencesSnapshot() []*notifv1.CategoryPreference {
	h.m.mu.Lock()
	opEnabled := h.m.opInAppEnabled
	h.m.mu.Unlock()
	return []*notifv1.CategoryPreference{
		{
			Category:     string(notifpub.CategorySecurity),
			OptOutPolicy: notifv1.OptOutPolicy_OPT_OUT_POLICY_REQUIRED,
			Channels: []*notifv1.ChannelPreference{
				{Channel: string(notifpub.ChannelInApp), Enabled: true, DefaultEnabled: true},
			},
		},
		{
			Category:     string(notifpub.CategoryOperational),
			OptOutPolicy: notifv1.OptOutPolicy_OPT_OUT_POLICY_CONFIGURABLE,
			Channels: []*notifv1.ChannelPreference{
				{Channel: string(notifpub.ChannelInApp), Enabled: opEnabled, DefaultEnabled: true},
			},
		},
	}
}

func TestMailpitAuditParsingAndThreshold(t *testing.T) {
	t.Parallel()

	rendered := []simlib.RenderedEmailItem{
		{
			TemplateID: "auth.otp.v1",
			Locale:     "en-US",
			Subject:    "Your sign-in code",
			HTMLBody:   `<div style="color:#111">482910</div>`,
			HTMLBytes:  35,
		},
		{
			TemplateID: "tenant.invited.v1",
			Locale:     "ja-JP",
			Subject:    "Tenant Invitation",
			HTMLBody:   `<div style="color:#111">Join</div>`,
			HTMLBytes:  33,
		},
	}

	runMockAudit := func(t *testing.T, scores map[string]float64, minScore float64) (galleryAuditReport, error) {
		t.Helper()
		const runID = "gal-test0001"
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
			resp := simlib.MailpitMessagesResponse{
				Total:         2,
				MessagesCount: 2,
				Messages: []simlib.MailpitMessageSummary{
					{ID: "msg-otp", Subject: simlib.GallerySubjectMarker(runID, "auth.otp.v1", "en-US") + " Your sign-in code"},
					{ID: "msg-inv", Subject: simlib.GallerySubjectMarker(runID, "tenant.invited.v1", "ja-JP") + " Tenant Invitation"},
				},
			}
			raw, _ := json.Marshal(resp)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		})
		mux.HandleFunc("GET /api/v1/message/{id}/html-check", func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			supported := scores[id]
			resp := simlib.MailpitHTMLCheckResponse{
				Total: simlib.MailpitHTMLCheckTotal{
					Nodes:       42,
					Tests:       20,
					Supported:   supported,
					Partial:     2.0,
					Unsupported: 100.0 - supported - 2.0,
				},
				Warnings: []simlib.MailpitHTMLCheckWarning{
					{
						Slug:     "css-border-radius",
						Title:    "border-radius",
						Category: "css",
						URL:      "https://www.caniemail.com/features/css-border-radius/",
						Score: simlib.MailpitHTMLWarningScore{
							Found:       2,
							Supported:   88.0,
							Partial:     4.0,
							Unsupported: 8.0,
						},
					},
				},
			}
			raw, _ := json.Marshal(resp)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		})
		mux.HandleFunc("GET /api/v1/message/{id}/link-check", func(w http.ResponseWriter, _ *http.Request) {
			resp := simlib.MailpitLinkCheckResponse{
				Errors: 0,
				Links: []simlib.MailpitCheckedLink{
					{URL: "http://127.0.0.1:3000/teams/invites/devsim-invite-token", StatusCode: 200, Status: "200 OK"},
				},
			}
			raw, _ := json.Marshal(resp)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		})

		srv := httptest.NewTestServer(t, mux)
		srv.Start()
		mp := simlib.NewMailpitClient(srv.URL, srv.Client(), simlib.DefaultMailpitListLimit)
		return simlib.AuditRenderedGallery(t.Context(), mp, runID, rendered, nil, minScore, true)
	}

	t.Run("pass_above_threshold", func(t *testing.T) {
		t.Parallel()
		rep, err := runMockAudit(t, map[string]float64{"msg-otp": 97.5, "msg-inv": 92.0}, 85.0)
		if err != nil {
			t.Fatalf("expected audit above threshold to pass, got %v", err)
		}
		if !rep.Passed || rep.FailedCount != 0 || len(rep.Emails) != 2 {
			t.Fatalf("unexpected passing audit report: %+v", rep)
		}
		if rep.Emails[0].HTMLScore != 97.5 || len(rep.Emails[0].Warnings) != 1 || rep.Emails[0].LinkCount != 1 {
			t.Fatalf("unexpected parsed audit details: %+v", rep.Emails[0])
		}
	})

	t.Run("fail_below_threshold", func(t *testing.T) {
		t.Parallel()
		rep, err := runMockAudit(t, map[string]float64{"msg-otp": 96.0, "msg-inv": 72.5}, 85.0)
		if !errors.Is(err, simlib.ErrHTMLScoreBelowThreshold) {
			t.Fatalf("expected %v, got %v", simlib.ErrHTMLScoreBelowThreshold, err)
		}
		if rep.Passed || rep.FailedCount != 1 {
			t.Fatalf("expected FailedCount=1 and Passed=false, got %+v", rep)
		}
		if rep.Emails[1].Passed || rep.Emails[1].HTMLScore != 72.5 {
			t.Fatalf("expected msg-inv to fail with score 72.5, got %+v", rep.Emails[1])
		}
	})
}

func TestRefusesRemoteTargetWithoutFlag(t *testing.T) {
	t.Parallel()

	baseLoopback := simOptions{
		baseURL:     "http://127.0.0.1:18080",
		internalURL: "http://[::1]:19090",
		mailpitURL:  "http://127.0.0.1:18025",
		smtpAddr:    "127.0.0.1:11025",
	}
	if err := validateTargetSafety(baseLoopback); err != nil {
		t.Fatalf("expected loopback targets to pass without -allow-remote, got %v", err)
	}

	remoteCases := map[string]func(*simOptions){
		"remote_base_url":     func(o *simOptions) { o.baseURL = "https://api.memoh.example" },
		"remote_internal_url": func(o *simOptions) { o.internalURL = "http://10.0.0.5:19090" },
		"remote_mailpit_url":  func(o *simOptions) { o.mailpitURL = "http://mailpit.internal:8025" },
		"remote_smtp_addr":    func(o *simOptions) { o.smtpAddr = "smtp.memoh.example:587" },
	}
	for name, mutate := range remoteCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := baseLoopback
			mutate(&opts)
			if err := validateTargetSafety(opts); !errors.Is(err, errRemoteTargetRefused) {
				t.Fatalf("validateTargetSafety(%s) = %v, want %v", name, err, errRemoteTargetRefused)
			}

			opts.allowRemote = true
			if err := validateTargetSafety(opts); err != nil {
				t.Fatalf("validateTargetSafety(%s, allowRemote=true) unexpectedly failed: %v", name, err)
			}
		})
	}
}

func TestOSSScenariosEndToEndWithMockServer(t *testing.T) {
	t.Parallel()

	t.Run("all_scenarios_with_explicit_seed_json", func(t *testing.T) {
		t.Parallel()
		mock := newMockOSSBackend()
		pubSrv := httptest.NewTestServer(t, mock.publicHandler(t))
		pubSrv.Start()

		seedJSON := fmt.Sprintf(
			`{"credentials":{"customer_session_token":%q}}`,
			mock.sessionCookieVal,
		)
		opts := simOptions{
			scenario: scenarioAll,
			baseURL:  pubSrv.URL,
			seedJSON: seedJSON,
		}
		logger := slog.New(slog.DiscardHandler)
		rep, err := executeSimMode(t.Context(), opts, logger)
		if err != nil {
			t.Fatalf("executeSimMode(all) failed: %v", err)
		}
		if rep.AuthOnboarding == nil || rep.AuthOnboarding.InboxCount != 1 || len(rep.AuthOnboarding.Steps) != 4 {
			t.Fatalf("unexpected onboarding report: %+v", rep.AuthOnboarding)
		}
		if rep.Security == nil || len(rep.Security.Steps) < 9 {
			t.Fatalf("unexpected security report: %+v", rep.Security)
		}
		var out bytes.Buffer
		if writeErr := writeSimSummary(&out, rep); writeErr != nil {
			t.Fatalf("writeSimSummary failed: %v", writeErr)
		}
		if !strings.Contains(out.String(), "Security:") {
			t.Fatalf("summary missing Security line:\n%s", out.String())
		}
	})

	t.Run("novice_single_tenant", func(t *testing.T) {
		t.Parallel()
		mock := newMockOSSBackend()
		mock.singleTenant = true
		pubSrv := httptest.NewTestServer(t, mock.publicHandler(t))
		pubSrv.Start()

		logger := slog.New(slog.DiscardHandler)
		rep, err := executeSimMode(t.Context(), simOptions{
			scenario: scenarioAll,
			baseURL:  pubSrv.URL,
		}, logger)
		if err != nil {
			t.Fatalf("executeSimMode(novice single_tenant) failed: %v", err)
		}
		if rep.AuthOnboarding == nil || rep.AuthOnboarding.TenantID != mock.tenantID {
			t.Fatalf("expected single_tenant onboarding to fall back to default tenant %q, got %+v", mock.tenantID, rep.AuthOnboarding)
		}
	})

	t.Run("rejects_unknown_and_retired_scenarios_and_parses_seed_file", func(t *testing.T) {
		t.Parallel()
		logger := slog.New(slog.DiscardHandler)
		for _, bad := range []string{"nonexistent", "email-gallery"} {
			if _, err := executeSimMode(t.Context(), simOptions{scenario: bad}, logger); !errors.Is(err, errInvalidScenario) {
				t.Fatalf("executeSimMode(%s) = %v, want %v", bad, err, errInvalidScenario)
			}
		}

		seedFile := filepath.Join(t.TempDir(), "seed.json")
		raw := `{"credentials":{"customer_session_token":"cust-tok"}}`
		if writeErr := os.WriteFile(seedFile, []byte(raw), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		creds, err := resolveSeedCreds(simOptions{seedJSON: seedFile})
		if err != nil {
			t.Fatalf("resolveSeedCreds(file) failed: %v", err)
		}
		if !creds.explicit || creds.customerSessionToken != "cust-tok" {
			t.Fatalf("unexpected parsed seed creds: %+v", creds)
		}
	})
}
