package simlib

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestValidateTargetSafety(t *testing.T) {
	t.Parallel()

	okURLs := map[string]string{
		"base-url":     "http://127.0.0.1:18080",
		"internal-url": "http://localhost:19090",
		"mailpit-url":  "http://[::1]:18025",
	}
	if err := ValidateTargetSafety(false, okURLs, "127.0.0.1:11025"); err != nil {
		t.Fatalf("expected loopback targets to pass: %v", err)
	}
	if err := ValidateTargetSafety(false, map[string]string{"base-url": "https://api.example.com"}, ""); !errors.Is(err, ErrRemoteTargetRefused) {
		t.Fatalf("expected ErrRemoteTargetRefused for remote URL, got %v", err)
	}
	if err := ValidateTargetSafety(false, nil, "smtp.example.com:587"); !errors.Is(err, ErrRemoteTargetRefused) {
		t.Fatalf("expected ErrRemoteTargetRefused for remote SMTP, got %v", err)
	}
	if err := ValidateTargetSafety(true, map[string]string{"base-url": "https://api.example.com"}, "smtp.example.com:587"); err != nil {
		t.Fatalf("expected allowRemote=true to pass, got %v", err)
	}
}

func TestOTPAndStatsHelpers(t *testing.T) {
	t.Parallel()

	code, err := ExtractOTPCode("Your verification code is: 654321\nValid for 10 min.")
	if err != nil || code != "654321" {
		t.Fatalf("ExtractOTPCode explicit = (%q, %v)", code, err)
	}
	fallback, err := ExtractOTPCode("Code 123456 expires soon")
	if err != nil || fallback != "123456" {
		t.Fatalf("ExtractOTPCode fallback = (%q, %v)", fallback, err)
	}
	if _, missingErr := ExtractOTPCode("no digits here"); missingErr == nil {
		t.Fatal("expected error for missing OTP")
	}

	rep := BuildLoadReport("tnt_1", 10, 2.0, []float64{5, 10, 15, 20, 100}, 4, 1, 0)
	if rep.TotalRequests != 5 || rep.AchievedRPS != 2.5 || rep.P50LatencyMS != 15 || rep.P99LatencyMS != 100 {
		t.Fatalf("unexpected load report: %+v", rep)
	}

	raw, err := BuildMultipartGalleryMessage("", "gal-1", RenderedEmailItem{
		TemplateID: "auth.otp.v1",
		Locale:     "en-US",
		Subject:    "Verify",
		TextBody:   "123456",
		HTMLBody:   "<p>123456</p>",
	})
	if err != nil || !strings.Contains(string(raw), "X-Memoh-Gallery-Run: gal-1") {
		t.Fatalf("unexpected MIME output: err=%v", err)
	}

	summary := summarizeFailedGalleryEmails([]GalleryEmailAuditResult{
		{TemplateID: "auth.otp.v1", Locale: "en-US", HTMLScore: 96.5, Passed: true},
		{
			TemplateID: "security.alert.v1",
			Locale:     "zh-CN",
			HTMLScore:  74.2,
			Passed:     false,
			Warnings: []GalleryWarningSummary{
				{Slug: "css-margin", Unsupported: 0},
				{Slug: "css-grid", Unsupported: 18.5},
				{Slug: "html-svg", Unsupported: 42.0},
			},
		},
	})
	if summary != "security.alert.v1[zh-CN]=74.2 [html-svg, css-grid]" {
		t.Fatalf("summarizeFailedGalleryEmails = %q", summary)
	}
}

func TestAttachSessionCookie(t *testing.T) {
	t.Parallel()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := AttachSessionCookie(jar, "http://127.0.0.1:18080", "local-token"); err != nil {
		t.Fatalf("AttachSessionCookie(http) failed: %v", err)
	}
	uHTTP, _ := url.Parse("http://127.0.0.1:18080")
	cookies := jar.Cookies(uHTTP)
	if len(cookies) != 1 || cookies[0].Name != iampub.LocalSessionCookieName || cookies[0].Value != "local-token" {
		t.Fatalf("unexpected HTTP session cookie: %+v", cookies)
	}

	if err := AttachSessionCookie(jar, "https://api.example.com", "tls-token"); err != nil {
		t.Fatalf("AttachSessionCookie(https) failed: %v", err)
	}
	uHTTPS, _ := url.Parse("https://api.example.com")
	tlsCookies := jar.Cookies(uHTTPS)
	if len(tlsCookies) != 1 || tlsCookies[0].Name != iampub.HostSessionCookieName || tlsCookies[0].Value != "tls-token" {
		t.Fatalf("unexpected HTTPS session cookie: %+v", tlsCookies)
	}

	if err := AttachSessionCookie(jar, "http://127.0.0.1:18080", ""); err == nil {
		t.Fatal("expected error for empty session token")
	}
}

func TestProtocolCorrelationAndProblemDetailHelpers(t *testing.T) {
	t.Parallel()

	reqID := telemetry.NewRequestID().String()
	const traceHex = "0123456789abcdef0123456789abcdef"

	if err := RequireCanonicalRequestID(reqID, SpoofedRequestID, "canonical"); err != nil {
		t.Fatalf("RequireCanonicalRequestID(valid) failed: %v", err)
	}
	if err := RequireCanonicalRequestID(SpoofedRequestID, SpoofedRequestID, "spoof"); err == nil {
		t.Fatal("expected RequireCanonicalRequestID to reject non-req_ spoofed ID")
	}
	if err := RequireCanonicalRequestID(reqID, reqID, "echoed"); err == nil {
		t.Fatal("expected RequireCanonicalRequestID to reject echoed spoofed ID")
	}

	if err := RequireValidTraceID(traceHex, "valid-trace"); err != nil {
		t.Fatalf("RequireValidTraceID(valid) failed: %v", err)
	}
	for _, bad := range []string{"", "00000000000000000000000000000000", "0123456789ABCDEF0123456789ABCDEF", "not-a-trace"} {
		if err := RequireValidTraceID(bad, "bad-trace"); err == nil {
			t.Fatalf("expected RequireValidTraceID(%q) to fail", bad)
		}
	}

	hdr := http.Header{}
	hdr.Set(httpkit.HeaderContentType, httpkit.MediaTypeProblemJSON)
	hdr.Set(httpkit.HeaderRequestID, reqID)
	hdr.Set(httpkit.HeaderTraceID, traceHex)
	body, err := json.Marshal(httpkit.ProblemDetail{
		Type:      ProblemTypePrefix + httpkit.CodeRouteNotFound,
		Title:     "Not Found",
		Status:    http.StatusNotFound,
		Detail:    "route not found",
		Instance:  ProblemInstancePrefix + reqID,
		Code:      httpkit.CodeRouteNotFound,
		Kind:      "not_found",
		RequestID: reqID,
		TraceID:   traceHex,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: http.StatusNotFound, Header: hdr}
	problem, err := RequireProblemDetail(resp, body, ProblemDetailCheck{
		Label:            "route-404",
		Status:           http.StatusNotFound,
		Code:             httpkit.CodeRouteNotFound,
		SpoofedRequestID: SpoofedRequestID,
	})
	if err != nil || problem.Code != httpkit.CodeRouteNotFound || problem.Instance != ProblemInstancePrefix+reqID {
		t.Fatalf("RequireProblemDetail(valid) = (%+v, %v)", problem, err)
	}

	charsetHdr := hdr.Clone()
	charsetHdr.Set(httpkit.HeaderContentType, "application/problem+json; charset=utf-8")
	if _, checkErr := RequireProblemDetail(&http.Response{StatusCode: http.StatusNotFound, Header: charsetHdr}, body, ProblemDetailCheck{
		Label:  "charset-param",
		Status: http.StatusNotFound,
		Code:   httpkit.CodeRouteNotFound,
	}); checkErr == nil {
		t.Fatal("expected RequireProblemDetail to reject non-bare application/problem+json; charset=utf-8")
	}

	badBody, _ := json.Marshal(httpkit.ProblemDetail{
		Type:      "about:blank",
		Title:     "Not Found",
		Status:    http.StatusNotFound,
		Instance:  ProblemInstancePrefix + reqID,
		Code:      httpkit.CodeRouteNotFound,
		RequestID: reqID,
		TraceID:   traceHex,
	})
	if _, checkErr := RequireProblemDetail(resp, badBody, ProblemDetailCheck{
		Label:  "about-blank",
		Status: http.StatusNotFound,
		Code:   httpkit.CodeRouteNotFound,
	}); checkErr == nil {
		t.Fatal("expected RequireProblemDetail to reject about:blank problem type")
	}

	missingInstBody, _ := json.Marshal(httpkit.ProblemDetail{
		Type:      ProblemTypePrefix + httpkit.CodeRouteNotFound,
		Title:     "Not Found",
		Status:    http.StatusNotFound,
		Code:      httpkit.CodeRouteNotFound,
		RequestID: reqID,
		TraceID:   traceHex,
	})
	if _, checkErr := RequireProblemDetail(resp, missingInstBody, ProblemDetailCheck{
		Label:  "missing-instance",
		Status: http.StatusNotFound,
		Code:   httpkit.CodeRouteNotFound,
	}); checkErr == nil {
		t.Fatal("expected RequireProblemDetail to reject missing RFC 9457 instance URI")
	}

	tid, err := trace.TraceIDFromHex(traceHex)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := trace.SpanIDFromHex("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	ctx := httpkit.WithRequestMeta(
		telemetry.WithRequestID(
			trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: tid,
				SpanID:  sid,
			})),
			reqID,
		),
		httpkit.RequestMeta{RequestID: reqID},
	)
	connectErr := rpckit.ToConnectError(ctx, apperr.FieldError(
		"pagination.invalid_limit",
		"limit must not be negative",
		"limit",
		apperr.ViolationMinValue,
		"must be >= 0",
	))
	detail, err := RequireConnectViolation(connectErr, hdr, ConnectViolationCheck{
		Label:            "neg-limit",
		Code:             connect.CodeInvalidArgument,
		DetailCode:       "pagination.invalid_limit",
		Field:            "limit",
		ViolationCode:    apperr.ViolationMinValue,
		SpoofedRequestID: SpoofedRequestID,
	})
	if err != nil || len(detail.GetFieldViolations()) != 1 {
		t.Fatalf("RequireConnectViolation(valid) = (%+v, %v)", detail, err)
	}
	if _, err := RequireConnectViolation(connectErr, hdr, ConnectViolationCheck{
		Label:         "wrong-field",
		Code:          connect.CodeInvalidArgument,
		DetailCode:    "pagination.invalid_limit",
		Field:         "other_field",
		ViolationCode: apperr.ViolationMinValue,
	}); err == nil {
		t.Fatal("expected RequireConnectViolation to fail on mismatched field")
	}
}

func TestStepVerifyEmailOTPHandlesSignupRequired(t *testing.T) {
	t.Parallel()

	writeProto := func(w http.ResponseWriter, msg proto.Message) {
		raw, err := proto.Marshal(msg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(raw)
	}

	var gotPendingCookie, gotCompleteCookie string
	var gotAccepted []*iamv1.AcceptedLegalDocument
	var gotTenantDisplayName string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /memoh.iam.v1.AuthService/VerifyEmailOTP", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:     iampub.HostSignupTicketCookieName,
			Value:    "mc_sgt_mockticket",
			Path:     "/",
			Secure:   true,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
		writeProto(w, &iamv1.VerifyEmailOTPResponse{
			Outcome: iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED,
		})
	})
	mux.HandleFunc("POST /memoh.iam.v1.AuthService/GetPendingSignup", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(iampub.HostSignupTicketCookieName); err == nil {
			gotPendingCookie = c.Value
		}
		writeProto(w, &iamv1.GetPendingSignupResponse{
			PendingSignup: &iamv1.PendingSignup{
				Email:                "new@dev.memoh.local",
				AuthMethod:           "EMAIL_OTP",
				SuggestedDisplayName: "New User",
				SuggestedTenantName:  "Personal Tenant",
				TenantMode:           iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_CREATE_PERSONAL,
				Locale:               DefaultLocale,
				RequiredLegalDocuments: []*iamv1.LegalDocument{
					{Type: "terms_of_service", Version: "2026-12-01", Url: "/legal/terms"},
					{Type: "privacy_policy", Version: "2026-12-01", Url: "/legal/privacy"},
				},
			},
		})
	})
	mux.HandleFunc("POST /memoh.iam.v1.AuthService/CompleteSignup", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(iampub.HostSignupTicketCookieName); err == nil {
			gotCompleteCookie = c.Value
		}
		body, _ := io.ReadAll(r.Body)
		var req iamv1.CompleteSignupRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotAccepted = req.GetAcceptedAgreements()
		gotTenantDisplayName = req.GetTenantDisplayName()
		writeProto(w, &iamv1.CompleteSignupResponse{
			Outcome:        iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED,
			User:           &iamv1.User{Id: "usr_signup_1"},
			ActiveTenantId: "tnt_signup_1",
		})
	})

	srv := httptest.NewTestServer(t, mux)
	srv.StartTLS()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := *srv.Client()
	httpClient.Jar = jar
	authClient := iamv1connect.NewAuthServiceClient(rpckit.NewClient(&httpClient, srv.URL))

	userID, tenantID, step, err := verifyEmailOTP(t.Context(), authClient, "new@dev.memoh.local", "chg_1", "123456", SimLoadTenantName)
	if err != nil {
		t.Fatalf("verifyEmailOTP failed: %v", err)
	}
	if userID != "usr_signup_1" || tenantID != "tnt_signup_1" || step.Name != "VerifyEmailOTP+CompleteSignup" {
		t.Fatalf("unexpected signup completion result: user=%q tenant=%q step=%+v", userID, tenantID, step)
	}
	if gotPendingCookie != "mc_sgt_mockticket" || gotCompleteCookie != "mc_sgt_mockticket" {
		t.Fatalf("signup ticket cookie not forwarded: pending=%q complete=%q", gotPendingCookie, gotCompleteCookie)
	}
	if gotTenantDisplayName != SimLoadTenantName {
		t.Fatalf("CompleteSignup tenant_display_name = %q, want %q", gotTenantDisplayName, SimLoadTenantName)
	}
	if len(gotAccepted) != 2 || gotAccepted[0].GetType() != "terms_of_service" || gotAccepted[1].GetType() != "privacy_policy" {
		t.Fatalf("unexpected accepted agreements: %+v", gotAccepted)
	}
}
