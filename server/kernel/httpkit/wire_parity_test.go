package httpkit_test

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func decodeConnectJSONDetail(t *testing.T, body []byte) (string, string, *commonv1.ErrorDetail) {
	t.Helper()
	var env struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"details"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal connect error JSON %q: %v", body, err)
	}
	if len(env.Details) == 0 {
		t.Fatalf("expected non-empty details in connect error JSON: %s", body)
	}
	raw, err := base64.RawStdEncoding.DecodeString(env.Details[0].Value)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(env.Details[0].Value)
		if err != nil {
			t.Fatalf("decode detail base64: %v", err)
		}
	}
	ed := &commonv1.ErrorDetail{}
	if err := proto.Unmarshal(raw, ed); err != nil {
		t.Fatalf("unmarshal memoh.common.v1.ErrorDetail: %v", err)
	}
	return env.Code, env.Message, ed
}

func TestEdgeAndRouterWireParityZeroPlainTextLeaks(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(httpkit.RawRouteSpec{OperationID: "onlyPost", Method: http.MethodPost, Path: "/v1/only-post"}, authctx.Public, func(w http.ResponseWriter, _ *http.Request) {
		httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	rt.RegisterRawHTTP(httpkit.RawRouteSpec{OperationID: "rateLimited", Method: http.MethodGet, Path: "/v1/rate-limited"}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		err := apperr.New(apperr.KindRateLimited, "iam.rate_limited", "slow down").
			WithRetryAfter(2500*time.Millisecond).
			WithViolationParams("email", "throttled", "try again later", map[string]string{"window_seconds": "60"})
		httpkit.WriteError(r.Context(), w, err)
	})
	rt.RegisterRawHTTP(httpkit.RawRouteSpec{OperationID: "softLocked", Method: http.MethodGet, Path: "/v1/soft-locked"}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		httpkit.WriteError(r.Context(), w, apperr.New(apperr.KindSoftLocked, "billing.soft_locked", "tenant is soft locked"))
	})
	rt.MountConnectProcedures("/demo.v1.DemoService/", []string{"/demo.v1.DemoService/Ping"}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	prov := telemetrytest.NewProviders(t)
	authn := &stubAuthenticator{byToken: map[string]authctx.AuthContext{}}
	handler := httpkit.EdgeMiddleware(rt, httpkit.EdgeConfig{TrustedOrigins: []string{"https://app.example.com"}}, authn, nil, otelhttp.WithTracerProvider(prov.TracerProvider))

	// 1. Unmatched 404 emits canonical ProblemDetail JSON with RFC 4151 tag URI, instance, bare media type, and server-minted req_ TypeID.
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/does-not-exist", nil)
	req404.Header.Set(httpkit.HeaderRequestID, "req-parity-404")
	handler.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound || rec404.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON {
		t.Fatalf("404 response = (%d, %q, %s)", rec404.Code, rec404.Header().Get("Content-Type"), rec404.Body.String())
	}
	var p404 httpkit.ProblemDetail
	if err := json.Unmarshal(rec404.Body.Bytes(), &p404); err != nil {
		t.Fatal(err)
	}
	if _, parseErr := telemetry.ParseRequestID(p404.RequestID); parseErr != nil {
		t.Fatalf("expected server-minted req_ TypeID in 404 ProblemDetail, got %q (%v)", p404.RequestID, parseErr)
	}
	if p404.Type != "tag:memoh.ai,2026:error/http.route_not_found" ||
		p404.Title != "Not Found" ||
		p404.Instance != "tag:memoh.ai,2026:request/"+p404.RequestID ||
		p404.Code != "http.route_not_found" || p404.Kind != "not_found" || p404.TraceID == "" {
		t.Fatalf("unexpected 404 ProblemDetail: %+v", p404)
	}

	// 2. Method mismatch 405 preserves Allow header and emits ProblemDetail JSON.
	rec405 := httptest.NewRecorder()
	req405 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/only-post", nil)
	handler.ServeHTTP(rec405, req405)
	if rec405.Code != http.StatusMethodNotAllowed || rec405.Header().Get("Allow") == "" || rec405.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON {
		t.Fatalf("405 response = (%d, Content-Type=%q, Allow=%q, %s)", rec405.Code, rec405.Header().Get("Content-Type"), rec405.Header().Get("Allow"), rec405.Body.String())
	}
	var p405 httpkit.ProblemDetail
	if err := json.Unmarshal(rec405.Body.Bytes(), &p405); err != nil ||
		p405.Type != "tag:memoh.ai,2026:error/http.method_not_allowed" ||
		p405.Title != "Invalid Input" ||
		p405.Instance != "tag:memoh.ai,2026:request/"+p405.RequestID ||
		p405.Code != "http.method_not_allowed" || p405.Kind != "invalid_input" {
		t.Fatalf("unexpected 405 ProblemDetail: %+v (%v)", p405, err)
	}

	// 3. Reject malformed X-Request-Id and emit canonical req_ TypeID.
	recBadReqID := httptest.NewRecorder()
	reqBadID := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/does-not-exist", nil)
	reqBadID.Header.Set(httpkit.HeaderRequestID, "bad req id\r\ninjected")
	handler.ServeHTTP(recBadReqID, reqBadID)
	if gotID := recBadReqID.Header().Get(httpkit.HeaderRequestID); gotID == "" || strings.ContainsAny(gotID, " \r\n") {
		t.Fatalf("expected sanitized generated X-Request-Id, got %q", gotID)
	} else if _, parseErr := telemetry.ParseRequestID(gotID); parseErr != nil {
		t.Fatalf("expected canonical req_ TypeID, got %q (%v)", gotID, parseErr)
	}

	// 4. CSRF rejection emits ProblemDetail on HTTP and Connect error JSON on Connect path.
	csrfHTTP := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/only-post", nil)
	csrfHTTP.Header.Set("Origin", "https://evil.example.org")
	csrfHTTP.Header.Set("Sec-Fetch-Site", "cross-site")
	recCSRFHTTP := httptest.NewRecorder()
	handler.ServeHTTP(recCSRFHTTP, csrfHTTP)
	var pCSRF httpkit.ProblemDetail
	if recCSRFHTTP.Code != http.StatusForbidden || json.Unmarshal(recCSRFHTTP.Body.Bytes(), &pCSRF) != nil || pCSRF.Code != "http.csrf_rejected" {
		t.Fatalf("unexpected HTTP CSRF rejection: (%d, %s)", recCSRFHTTP.Code, recCSRFHTTP.Body.String())
	}

	csrfConnect := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Ping", strings.NewReader("{}"))
	csrfConnect.Header.Set("Origin", "https://evil.example.org")
	csrfConnect.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfConnect.Header.Set("Content-Type", "application/json")
	recCSRFConnect := httptest.NewRecorder()
	handler.ServeHTTP(recCSRFConnect, csrfConnect)
	if recCSRFConnect.Code != http.StatusForbidden {
		t.Fatalf("Connect CSRF status = %d, want 403", recCSRFConnect.Code)
	}
	_, _, edCSRF := decodeConnectJSONDetail(t, recCSRFConnect.Body.Bytes())
	if edCSRF.GetCode() != "http.csrf_rejected" || edCSRF.GetKind() != "permission_denied" || edCSRF.GetHttpStatus() != 403 {
		t.Fatalf("unexpected Connect CSRF ErrorDetail: %+v", edCSRF)
	}

	// 5. Invalid explicit Bearer token is rejected immediately at edge on RawHTTP paths.
	badBearer := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/rate-limited", nil)
	badBearer.Header.Set("Authorization", "Bearer bogus_token")
	recBearer := httptest.NewRecorder()
	handler.ServeHTTP(recBearer, badBearer)
	var pAuth httpkit.ProblemDetail
	if recBearer.Code != http.StatusUnauthorized || json.Unmarshal(recBearer.Body.Bytes(), &pAuth) != nil || pAuth.Code != "auth.invalid_token" {
		t.Fatalf("expected 401 auth.invalid_token at edge for RawHTTP, got (%d, %s)", recBearer.Code, recBearer.Body.String())
	}

	// 6. Retry-After + RetryAfterMs + FieldViolations + SoftLocked 402 + CORS Expose Retry-After.
	recRate := httptest.NewRecorder()
	reqRate := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/rate-limited", nil)
	reqRate.Header.Set("Origin", "https://app.example.com")
	handler.ServeHTTP(recRate, reqRate)
	var pRate httpkit.ProblemDetail
	if recRate.Code != http.StatusTooManyRequests || recRate.Header().Get("Retry-After") != "3" ||
		recRate.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON ||
		!hasHeaderToken(recRate.Header().Get("Access-Control-Expose-Headers"), "Retry-After") ||
		json.Unmarshal(recRate.Body.Bytes(), &pRate) != nil ||
		pRate.Type != "tag:memoh.ai,2026:error/iam.rate_limited" ||
		pRate.Title != "Rate Limited" ||
		pRate.Instance != "tag:memoh.ai,2026:request/"+pRate.RequestID ||
		!pRate.Retryable || pRate.RetryAfterMs != 2500 ||
		len(pRate.FieldViolations) != 1 || pRate.FieldViolations[0].Params["window_seconds"] != "60" {
		t.Fatalf("unexpected rate limited response: code=%d headers=%v body=%s", recRate.Code, recRate.Header(), recRate.Body.String())
	}

	recSoft := httptest.NewRecorder()
	handler.ServeHTTP(recSoft, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/soft-locked", nil))
	var pSoft httpkit.ProblemDetail
	if recSoft.Code != http.StatusPaymentRequired || json.Unmarshal(recSoft.Body.Bytes(), &pSoft) != nil ||
		pSoft.Type != "tag:memoh.ai,2026:error/billing.soft_locked" ||
		pSoft.Title != "Account Restricted" ||
		pSoft.Instance != "tag:memoh.ai,2026:request/"+pSoft.RequestID ||
		pSoft.Kind != "soft_locked" || pSoft.Status != http.StatusPaymentRequired {
		t.Fatalf("unexpected soft_locked response: (%d, %s)", recSoft.Code, recSoft.Body.String())
	}
}

func TestWireParityTagURIAndFieldViolationParams(t *testing.T) {
	t.Parallel()

	reqID := telemetry.NewRequestID().String()
	ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{RequestID: reqID})
	valErr := apperr.NewValidator("item.invalid_input", "invalid item input").
		AddWithParams("reason", apperr.ViolationMinLength, "must be at least 4 characters", map[string]string{"min": "4"}).
		AddWithParams("ends_at", apperr.ViolationMustBeAfter, "must be after starts_at", map[string]string{"target": "starts_at"}).
		Err()

	recHTTP := httptest.NewRecorder()
	httpkit.WriteError(ctx, recHTTP, valErr)
	var problem httpkit.ProblemDetail
	if recHTTP.Code != http.StatusBadRequest || recHTTP.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON || json.Unmarshal(recHTTP.Body.Bytes(), &problem) != nil {
		t.Fatalf("unexpected HTTP error response: status=%d ct=%q body=%s", recHTTP.Code, recHTTP.Header().Get("Content-Type"), recHTTP.Body.String())
	}
	if problem.Type != "tag:memoh.ai,2026:error/item.invalid_input" ||
		problem.Title != "Invalid Input" ||
		problem.Instance != "tag:memoh.ai,2026:request/"+reqID ||
		problem.Code != "item.invalid_input" || problem.RequestID != reqID {
		t.Fatalf("unexpected ProblemDetail header fields: %+v", problem)
	}
	if len(problem.FieldViolations) != 2 ||
		problem.FieldViolations[0].Field != "reason" || problem.FieldViolations[0].Code != apperr.ViolationMinLength || problem.FieldViolations[0].Params["min"] != "4" ||
		problem.FieldViolations[1].Field != "ends_at" || problem.FieldViolations[1].Code != apperr.ViolationMustBeAfter || problem.FieldViolations[1].Params["target"] != "starts_at" {
		t.Fatalf("unexpected HTTP FieldViolations: %+v", problem.FieldViolations)
	}

	recConnect := httptest.NewRecorder()
	reqConnect := httptest.NewRequestWithContext(ctx, http.MethodPost, "/demo.v1.DemoService/Create", strings.NewReader("{}"))
	reqConnect.Header.Set("Content-Type", "application/json")
	httpkit.WriteConnectError(ctx, recConnect, reqConnect, valErr, 0)
	code, msg, ed := decodeConnectJSONDetail(t, recConnect.Body.Bytes())
	if recConnect.Code != http.StatusBadRequest || code != connect.CodeInvalidArgument.String() || msg != "invalid item input" {
		t.Fatalf("unexpected Connect error: status=%d code=%q msg=%q", recConnect.Code, code, msg)
	}
	if ed.GetCode() != problem.Code || ed.GetKind() != problem.Kind || ed.GetRequestId() != reqID {
		t.Fatalf("Connect ErrorDetail diverged from ProblemDetail: ed=%+v problem=%+v", ed, problem)
	}
	fvs := ed.GetFieldViolations()
	if len(fvs) != 2 ||
		fvs[0].GetField() != "reason" || fvs[0].GetCode() != apperr.ViolationMinLength || fvs[0].GetParams()["min"] != "4" ||
		fvs[1].GetField() != "ends_at" || fvs[1].GetCode() != apperr.ViolationMustBeAfter || fvs[1].GetParams()["target"] != "starts_at" {
		t.Fatalf("unexpected Connect FieldViolations: %+v", fvs)
	}
}

func TestKindPreconditionHTTPAndConnectMapping(t *testing.T) {
	t.Parallel()

	if got := httpkit.MapKindToConnectCode(apperr.KindPrecondition); got != connect.CodeFailedPrecondition {
		t.Fatalf("MapKindToConnectCode(KindPrecondition) = %v, want failed_precondition", got)
	}
	if got := httpkit.MapKindToConnectCode(apperr.KindConflict); got != connect.CodeAlreadyExists {
		t.Fatalf("MapKindToConnectCode(KindConflict) = %v, want already_exists", got)
	}

	preErr := apperr.New(apperr.KindPrecondition, "resource.invalid_state", "resource state does not permit action")

	// HTTP ProblemDetail returns 409 Conflict with kind="failed_precondition" and stable title; omits instance when RequestID is absent.
	recHTTP := httptest.NewRecorder()
	httpkit.WriteError(t.Context(), recHTTP, preErr)
	var problem httpkit.ProblemDetail
	if recHTTP.Code != http.StatusConflict || recHTTP.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON || json.Unmarshal(recHTTP.Body.Bytes(), &problem) != nil ||
		problem.Status != http.StatusConflict || problem.Title != "Precondition Failed" || problem.Instance != "" ||
		problem.Type != "tag:memoh.ai,2026:error/resource.invalid_state" ||
		problem.Kind != "failed_precondition" || problem.Code != "resource.invalid_state" {
		t.Fatalf("unexpected KindPrecondition ProblemDetail: status=%d ct=%q body=%s", recHTTP.Code, recHTTP.Header().Get("Content-Type"), recHTTP.Body.String())
	}
	if strings.Contains(recHTTP.Body.String(), `"instance"`) {
		t.Fatalf("expected instance to be omitted when RequestID is empty: %s", recHTTP.Body.String())
	}

	// Connect Error returns CodeFailedPrecondition with ErrorDetail.kind="failed_precondition" and http_status=409.
	env := apperr.Resolve(preErr, "req-pre", "trace-pre")
	ce := httpkit.BuildConnectErrorFromEnvelope(env)
	if ce.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("BuildConnectErrorFromEnvelope(KindPrecondition) code = %v, want failed_precondition", ce.Code())
	}
	recConnect := httptest.NewRecorder()
	reqConnect := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Mutate", strings.NewReader("{}"))
	reqConnect.Header.Set("Content-Type", "application/json")
	httpkit.WriteConnectError(t.Context(), recConnect, reqConnect, preErr, 0)
	code, msg, ed := decodeConnectJSONDetail(t, recConnect.Body.Bytes())
	if recConnect.Code != http.StatusBadRequest || code != connect.CodeFailedPrecondition.String() ||
		msg != "resource state does not permit action" ||
		ed.GetKind() != "failed_precondition" || ed.GetHttpStatus() != http.StatusConflict || ed.GetCode() != "resource.invalid_state" {
		t.Fatalf("unexpected KindPrecondition Connect error: status=%d code=%q msg=%q detail=%+v", recConnect.Code, code, msg, ed)
	}
}

func TestEdgeSkipsAuthnForUnregisteredRoutesAndPreserves404(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterProbes()
	rt.RegisterWebhook(
		httpkit.WebhookSpec{OperationID: "testHook", Provider: "acme", Path: "/webhooks/acme"},
		httpkit.SignatureVerifierFunc(func(*http.Request, []byte) error { return nil }),
		func(context.Context, http.Header, []byte) error { return nil },
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "knownGet", Method: http.MethodGet, Path: "/v1/known"},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		},
	)
	rt.MountConnectProcedures(
		"/demo.v1.DemoService/",
		[]string{"/demo.v1.DemoService/Ping"},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/demo.v1.DemoService/Ping" {
				httpkit.WriteConnectError(r.Context(), w, r, apperr.New(apperr.KindNotFound, "rpc.procedure_not_found", "procedure not found"), http.StatusNotFound)
				return
			}
			httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}),
	)

	// Verify HasRoute directly for registered vs unregistered/cross-plane paths.
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{method: http.MethodGet, path: "/healthz", want: true},
		{method: http.MethodGet, path: "/readyz", want: true},
		{method: http.MethodPost, path: "/webhooks/acme", want: true},
		{method: http.MethodGet, path: "/v1/known", want: true},
		{method: http.MethodPost, path: "/demo.v1.DemoService/Ping", want: true},
		{method: http.MethodPost, path: "/demo.v1.DemoService/UnknownMethod", want: false},
		{method: http.MethodPost, path: "/example.admin.v1.AdminService/ExportTenantEvents", want: false},
		{method: http.MethodGet, path: "/does-not-exist", want: false},
		{method: http.MethodPost, path: "/v1/known", want: false},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
		if got := rt.HasRoute(req); got != tc.want {
			t.Errorf("HasRoute(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}

	var authCalls int
	authn := httpkit.AuthenticatorFunc(func(*http.Request) (authctx.AuthContext, error) {
		authCalls++
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, "auth.invalid_token", "invalid token")
	})
	handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

	// Unregistered HTTP path, cross-plane RPC service, and unknown RPC method with invalid Bearer MUST return 404 without calling authn.
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		connect bool
	}{
		{name: "unknown_http_path", method: http.MethodGet, path: "/unregistered/path"},
		{name: "cross_plane_rpc_service", method: http.MethodPost, path: "/example.admin.v1.AdminService/ExportTenantEvents", connect: true},
		{name: "unknown_method_on_mounted_service", method: http.MethodPost, path: "/demo.v1.DemoService/UnknownMethod", connect: true},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer invalid_garbage_token")
		if tc.connect {
			req.Header.Set("Connect-Protocol-Version", "1")
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404; body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if authCalls != 0 {
		t.Fatalf("expected 0 Authenticator calls for unregistered routes, got %d", authCalls)
	}

	// Registered HTTP route and registered ConnectRPC procedure with invalid Bearer MUST still invoke authn and return 401.
	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{name: "registered_raw_http", method: http.MethodGet, path: "/v1/known"},
		{name: "registered_connect_proc", method: http.MethodPost, path: "/demo.v1.DemoService/Ping"},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer invalid_garbage_token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401; body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if authCalls != 2 {
		t.Fatalf("expected 2 Authenticator calls for registered routes, got %d", authCalls)
	}
}

func TestProblemDetailTitlesByKind(t *testing.T) {
	t.Parallel()

	reqID := telemetry.NewRequestID().String()
	ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{RequestID: reqID})
	cases := []struct {
		kind      apperr.Kind
		wantTitle string
	}{
		{kind: apperr.KindInvalidInput, wantTitle: "Invalid Input"},
		{kind: apperr.KindUnauthenticated, wantTitle: "Unauthenticated"},
		{kind: apperr.KindPermissionDenied, wantTitle: "Permission Denied"},
		{kind: apperr.KindSoftLocked, wantTitle: "Account Restricted"},
		{kind: apperr.KindNotFound, wantTitle: "Not Found"},
		{kind: apperr.KindConflict, wantTitle: "Conflict"},
		{kind: apperr.KindPrecondition, wantTitle: "Precondition Failed"},
		{kind: apperr.KindRateLimited, wantTitle: "Rate Limited"},
		{kind: apperr.KindResourceExhausted, wantTitle: "Resource Exhausted"},
		{kind: apperr.KindDependency, wantTitle: "Dependency Unavailable"},
		{kind: apperr.KindCanceled, wantTitle: "Request Canceled"},
		{kind: apperr.KindTimeout, wantTitle: "Request Timeout"},
		{kind: apperr.KindInternal, wantTitle: "Internal Error"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		err := apperr.New(tc.kind, "demo."+tc.kind.String(), "safe detail")
		if tc.kind == apperr.KindInvalidInput {
			err = apperr.FieldError("demo.invalid_input", "safe detail", "name", apperr.ViolationRequired, "name is required")
		}
		httpkit.WriteError(ctx, rec, err)
		if rec.Header().Get("Content-Type") != httpkit.MediaTypeProblemJSON {
			t.Fatalf("kind=%s Content-Type = %q, want %q", tc.kind, rec.Header().Get("Content-Type"), httpkit.MediaTypeProblemJSON)
		}
		var pd httpkit.ProblemDetail
		if unmarshalErr := json.Unmarshal(rec.Body.Bytes(), &pd); unmarshalErr != nil {
			t.Fatalf("kind=%s unmarshal: %v", tc.kind, unmarshalErr)
		}
		if pd.Title != tc.wantTitle {
			t.Errorf("kind=%s Title = %q, want %q", tc.kind, pd.Title, tc.wantTitle)
		}
		if pd.Type != "tag:memoh.ai,2026:error/demo."+tc.kind.String() {
			t.Errorf("kind=%s Type = %q", tc.kind, pd.Type)
		}
		if pd.Instance != "tag:memoh.ai,2026:request/"+reqID {
			t.Errorf("kind=%s Instance = %q, want %q", tc.kind, pd.Instance, "tag:memoh.ai,2026:request/"+reqID)
		}
	}
}
