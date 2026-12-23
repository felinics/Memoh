package transport_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func TestAvatarServingHeadersPathValidationAndConnectRPCs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	uid := public.NewUserID()
	tid := public.NewTenantID()

	avatars := iamtest.NewFakeAvatarStore()
	samplePNG := iamtest.SamplePNG(32, 32, color.RGBA{R: 99, G: 44, B: 200, A: 255})
	userKey, err := avatars.NewUserKey(uid)
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}
	tenantKey, err := avatars.NewTenantKey(tid)
	if err != nil {
		t.Fatalf("NewTenantKey: %v", err)
	}
	avatars.SeedObject(userKey, samplePNG)
	avatars.SeedObject(tenantKey, samplePNG)

	stub := &stubTransportService{
		users: []public.User{{ID: uid, Email: "ada@memoh.ai", DisplayName: "Ada", AvatarObjectKey: userKey, CreatedAt: now}},
		tenants: map[public.TenantID]public.Tenant{
			tid: {ID: tid, Slug: "acme", DisplayName: "Acme", AvatarObjectKey: tenantKey, CreatedBy: uid, Status: public.TenantActive, CreatedAt: now},
		},
	}

	const publicBase = "https://api.memoh.example"
	svcs := stub.services(nil)
	svcs.Avatars = avatars
	h := transport.New(svcs, transport.Options{
		PublicBaseURL:  publicBase,
		AvatarsEnabled: true,
	})

	var authCalls atomic.Int32
	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.TrustedOrigins = []string{"https://app.memoh.example"}
	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithEdgeConfig(edgeCfg),
		rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			authCalls.Add(1)
			if r.Header.Get("Authorization") == "Bearer owner-tok" {
				ac := authctxtest.Customer(uid.UUID(), tid.UUID(), append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
				ac.SessionID = public.NewSessionID().String()
				return ac, nil
			}
			if r.Header.Get("Authorization") != "" {
				return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, "auth.invalid_token", "invalid token")
			}
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		})),
	)

	// 1. Unauthenticated GET /auth/v1/avatars/{kind}/{id}/{file} serves immutable WebP with hardened CDN-clean headers
	//    (no Vary: Origin, no ACAO/ACAC, no Set-Cookie) and bypasses cookie session auth when a browser sends a same-site Cookie.
	for _, key := range []string{userKey, tenantKey} {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+public.AvatarRoutePrefix+"/"+key, nil)
		if reqErr != nil {
			t.Fatalf("NewRequest: %v", reqErr)
		}
		req.Header.Set("Cookie", "__Host-memoh_sid=same-site-session-cookie")
		req.Header.Set("Origin", "https://app.memoh.example")
		resp, doErr := srv.Client().Do(req)
		if doErr != nil {
			t.Fatalf("GET %s failed: %v", key, doErr)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", key, resp.StatusCode)
		}
		if !bytes.Equal(body, samplePNG) {
			t.Fatalf("GET %s body mismatch: got %d bytes, want %d", key, len(body), len(samplePNG))
		}
		wantHeaders := map[string]string{
			"Content-Type":                 "image/webp",
			"Content-Disposition":          "inline",
			"Content-Length":               strconv.Itoa(len(samplePNG)),
			"ETag":                         `"` + path.Base(key) + `"`,
			"Cache-Control":                "public, max-age=31536000, immutable",
			"X-Content-Type-Options":       "nosniff",
			"Content-Security-Policy":      "default-src 'none'; sandbox",
			"Cross-Origin-Resource-Policy": "cross-origin",
		}
		for k, want := range wantHeaders {
			if got := resp.Header.Get(k); got != want {
				t.Errorf("GET %s header %s = %q, want %q", key, k, got, want)
			}
		}
		for _, forbidden := range []string{
			"Vary",
			"Access-Control-Allow-Origin",
			"Access-Control-Allow-Credentials",
			"Access-Control-Expose-Headers",
			"Set-Cookie",
		} {
			if vals := resp.Header.Values(forbidden); len(vals) > 0 {
				t.Errorf("GET %s emitted forbidden CDN header %s=%v", key, forbidden, vals)
			}
		}
	}
	if got := authCalls.Load(); got != 0 {
		t.Fatalf("expected Cookie-only avatar GETs to skip Authenticator, got %d calls", got)
	}

	// Explicit invalid Authorization Bearer on avatar route still rejects with 401 and Cache-Control: no-store.
	badBearerReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+public.AvatarRoutePrefix+"/"+userKey, nil)
	badBearerReq.Header.Set("Authorization", "Bearer invalid-tok")
	badBearerResp, err := srv.Client().Do(badBearerReq)
	if err != nil {
		t.Fatalf("GET with invalid bearer failed: %v", err)
	}
	_ = badBearerResp.Body.Close()
	if badBearerResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET with invalid bearer status = %d, want 401", badBearerResp.StatusCode)
	}
	if cc := badBearerResp.Header.Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("GET with invalid bearer Cache-Control = %q, want %q", cc, httpkit.CacheControlNoStore)
	}

	// HEAD uses HeadObject metadata only without fetching object bytes via GetObject, and keeps headers CDN-clean.
	getsBeforeHead := avatars.GetCalls()
	headsBeforeHead := avatars.HeadCalls()
	headReq, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, srv.URL()+public.AvatarRoutePrefix+"/"+userKey, nil)
	headReq.Header.Set("Origin", "https://app.memoh.example")
	headResp, err := srv.Client().Do(headReq)
	if err != nil {
		t.Fatalf("HEAD %s failed: %v", userKey, err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD status=%d bodyLen=%d, want 200 and 0", headResp.StatusCode, len(headBody))
	}
	if avatars.HeadCalls() != headsBeforeHead+1 || avatars.GetCalls() != getsBeforeHead {
		t.Fatalf("HEAD must call HeadObject without GetObject: headCalls=%d->%d getCalls=%d->%d",
			headsBeforeHead, avatars.HeadCalls(), getsBeforeHead, avatars.GetCalls())
	}
	if gotLen := headResp.Header.Get("Content-Length"); gotLen != strconv.Itoa(len(samplePNG)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", gotLen, len(samplePNG))
	}
	if gotETag := headResp.Header.Get("ETag"); gotETag != `"`+path.Base(userKey)+`"` {
		t.Fatalf("HEAD ETag = %q, want %q", gotETag, `"`+path.Base(userKey)+`"`)
	}
	if vals := headResp.Header.Values("Vary"); len(vals) > 0 {
		t.Fatalf("HEAD emitted Vary=%v, want none", vals)
	}

	// 2. Mount with a real non-nil registrar on an isolated router, confirm valid key returns 200,
	//    and assert every missing/invalid/traversal path hits handleGetAvatar with RFC 9457 iam.avatar_not_found.
	router := httpkit.NewRouter()
	h.RegisterPublic(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), router)

	validRec := httptest.NewRecorder()
	router.ServeHTTP(validRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+userKey, nil))
	if validRec.Code != http.StatusOK || !bytes.Equal(validRec.Body.Bytes(), samplePNG) {
		t.Fatalf("mounted router GET valid user avatar = %d (bytes=%d), want 200", validRec.Code, validRec.Body.Len())
	}

	missingKey, _ := avatars.NewUserKey(public.NewUserID())
	for _, badPath := range []string{
		public.AvatarRoutePrefix + "/" + missingKey,
		public.AvatarRoutePrefix + "/admins/" + uid.String() + "/" + uuid.NewV7().String() + ".webp",
		public.AvatarRoutePrefix + "/users/" + tid.String() + "/" + uuid.NewV7().String() + ".webp",
		public.AvatarRoutePrefix + "/users/" + uid.String() + "/" + uuid.NewV4().String() + ".webp",
		public.AvatarRoutePrefix + "/users/" + uid.String() + "/" + uuid.NewV7().String() + ".svg",
		public.AvatarRoutePrefix + "/users/..%2f" + uid.String() + "/" + uuid.NewV7().String() + ".webp",
		public.AvatarRoutePrefix + "/users/" + uid.String() + "/..%5c" + uuid.NewV7().String() + ".webp",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+badPath, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assertProblemResponse(t, "GET "+badPath, rec, http.StatusNotFound, public.CodeAvatarNotFound)
	}

	// 3. Disabled avatars store (h.avatars == nil) invokes handleGetAvatar and returns RFC 9457 404 iam.avatar_not_found.
	disabledH := transport.New(stub.services(nil), transport.Options{})
	disabledRouter := httpkit.NewRouter()
	disabledH.RegisterPublic(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), disabledRouter)
	rec := httptest.NewRecorder()
	disabledRouter.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+userKey, nil))
	assertProblemResponse(t, "GET with nil Avatars", rec, http.StatusNotFound, public.CodeAvatarNotFound)

	// 4. Storage access_denied MUST return sanitized HTTP 503 (never 403) to unauthenticated callers.
	avatars.SetGetErr(apperr.New(apperr.KindPermissionDenied, storage.CodeAccessDenied, "bucket access denied"))
	deniedRec := httptest.NewRecorder()
	router.ServeHTTP(deniedRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+userKey, nil))
	avatars.SetGetErr(nil)
	assertProblemResponse(t, "GET with storage access_denied", deniedRec, http.StatusServiceUnavailable, public.CodeStoreFailed)

	// 5. Oversized stored object (> 2 MiB), chunked oversized/empty, and mid-stream read errors MUST return
	//    sanitized HTTP 503 with NO immutable Cache-Control header.
	oversizedKey, _ := avatars.NewUserKey(public.NewUserID())
	avatars.SeedObject(oversizedKey, bytes.Repeat([]byte{0x01}, public.AvatarMaxBytes+1))
	oversizedRec := httptest.NewRecorder()
	router.ServeHTTP(oversizedRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+oversizedKey, nil))
	assertProblemResponse(t, "GET oversized stored avatar", oversizedRec, http.StatusServiceUnavailable, public.CodeStoreFailed)
	if cc := oversizedRec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("oversized error response leaked immutable Cache-Control: %q", cc)
	}

	// Chunked (ContentLength==0) valid small avatar succeeds with exact buffered Content-Length;
	// chunked oversized and 0-byte objects return 503 without immutable cache headers.
	avatars.SetZeroContentLength(true)
	chunkedValidRec := httptest.NewRecorder()
	router.ServeHTTP(chunkedValidRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+userKey, nil))
	if chunkedValidRec.Code != http.StatusOK || !bytes.Equal(chunkedValidRec.Body.Bytes(), samplePNG) || chunkedValidRec.Header().Get("Content-Length") != strconv.Itoa(len(samplePNG)) {
		t.Fatalf("chunked valid GET = %d len=%d hdr=%q, want 200", chunkedValidRec.Code, chunkedValidRec.Body.Len(), chunkedValidRec.Header().Get("Content-Length"))
	}
	chunkedOverRec := httptest.NewRecorder()
	router.ServeHTTP(chunkedOverRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+oversizedKey, nil))
	assertProblemResponse(t, "GET chunked oversized avatar", chunkedOverRec, http.StatusServiceUnavailable, public.CodeStoreFailed)
	if cc := chunkedOverRec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("chunked oversized error response leaked immutable Cache-Control: %q", cc)
	}
	emptyKey, _ := avatars.NewUserKey(public.NewUserID())
	avatars.SeedObject(emptyKey, nil)
	emptyRec := httptest.NewRecorder()
	router.ServeHTTP(emptyRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+emptyKey, nil))
	assertProblemResponse(t, "GET empty stored avatar", emptyRec, http.StatusServiceUnavailable, public.CodeStoreFailed)
	avatars.SetZeroContentLength(false)

	// Mid-stream read error fails before writing 200 or immutable headers.
	avatars.SetReadErr(errors.New("upstream connection reset"))
	readErrRec := httptest.NewRecorder()
	router.ServeHTTP(readErrRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+public.AvatarRoutePrefix+"/"+userKey, nil))
	avatars.SetReadErr(nil)
	assertProblemResponse(t, "GET mid-stream read error", readErrRec, http.StatusServiceUnavailable, public.CodeStoreFailed)
	if cc := readErrRec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("mid-stream error response leaked immutable Cache-Control: %q", cc)
	}

	// Circuit-breaker suppression: when AvatarsEnabled=false, read RPCs omit avatar_url even when DB key exists.
	disabledRPC := transport.New(stub.services(nil), transport.Options{
		PublicBaseURL:  publicBase,
		AvatarsEnabled: false,
	})
	meCtx := authctx.WithContext(t.Context(), authctxtest.Customer(uid.UUID(), tid.UUID(), append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...))
	meResp, err := disabledRPC.Account.GetMe(meCtx, &iamv1.GetMeRequest{})
	if err != nil || meResp.GetUser().GetAvatarUrl() != "" {
		t.Fatalf("disabled AvatarsEnabled GetMe avatar_url = %q (err=%v), want empty", meResp.GetUser().GetAvatarUrl(), err)
	}
	curTenantResp, err := disabledRPC.Tenant.GetCurrentTenant(meCtx, &iamv1.GetCurrentTenantRequest{})
	if err != nil || curTenantResp.GetTenant().GetAvatarUrl() != "" {
		t.Fatalf("disabled AvatarsEnabled GetCurrentTenant avatar_url = %q (err=%v), want empty", curTenantResp.GetTenant().GetAvatarUrl(), err)
	}

	// 6. ConnectRPC UploadMyAvatar / DeleteMyAvatar / UploadTenantAvatar / DeleteTenantAvatar populate avatar_url.
	accountClient := iamv1connect.NewAccountServiceClient(srv.ConnectClient())
	tenantClient := iamv1connect.NewTenantServiceClient(srv.ConnectClient())
	ownerCtx := func() context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer owner-tok")
		return ctx
	}

	upUserResp, err := accountClient.UploadMyAvatar(ownerCtx(), &iamv1.UploadMyAvatarRequest{
		ImageData:   samplePNG,
		ContentType: "image/png",
	})
	if err != nil {
		t.Fatalf("UploadMyAvatar RPC failed: %v", err)
	}
	wantUserPrefix := publicBase + public.AvatarRoutePrefix + "/users/" + uid.String() + "/"
	if !strings.HasPrefix(upUserResp.GetUser().GetAvatarUrl(), wantUserPrefix) {
		t.Fatalf("UploadMyAvatar avatar_url = %q, want prefix %q", upUserResp.GetUser().GetAvatarUrl(), wantUserPrefix)
	}

	delUserResp, err := accountClient.DeleteMyAvatar(ownerCtx(), &iamv1.DeleteMyAvatarRequest{})
	if err != nil || delUserResp.GetUser().GetAvatarUrl() != "" {
		t.Fatalf("DeleteMyAvatar RPC = (%+v, %v), want empty avatar_url", delUserResp, err)
	}

	upTenantResp, err := tenantClient.UploadTenantAvatar(ownerCtx(), &iamv1.UploadTenantAvatarRequest{
		ImageData:   samplePNG,
		ContentType: "image/png",
	})
	if err != nil {
		t.Fatalf("UploadTenantAvatar RPC failed: %v", err)
	}
	wantTenantPrefix := publicBase + public.AvatarRoutePrefix + "/tenants/" + tid.String() + "/"
	if !strings.HasPrefix(upTenantResp.GetTenant().GetAvatarUrl(), wantTenantPrefix) {
		t.Fatalf("UploadTenantAvatar avatar_url = %q, want prefix %q", upTenantResp.GetTenant().GetAvatarUrl(), wantTenantPrefix)
	}

	delTenantResp, err := tenantClient.DeleteTenantAvatar(ownerCtx(), &iamv1.DeleteTenantAvatarRequest{})
	if err != nil || delTenantResp.GetTenant().GetAvatarUrl() != "" {
		t.Fatalf("DeleteTenantAvatar RPC = (%+v, %v), want empty avatar_url", delTenantResp, err)
	}
}

func assertProblemResponse(t *testing.T, label string, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("%s status = %d, want %d (body=%s)", label, rec.Code, wantStatus, rec.Body.String())
	}
	if cc := rec.Header().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("%s Cache-Control = %q, want %q", label, cc, httpkit.CacheControlNoStore)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("%s Content-Type = %q, want application/problem+json", label, ct)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s decode problem+json: %v (raw=%s)", label, err, rec.Body.String())
	}
	if body.Code != wantCode {
		t.Fatalf("%s problem code = %q, want %q (raw=%s)", label, body.Code, wantCode, rec.Body.String())
	}
}

func TestAvatarIfNoneMatchAndCDNModeA(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	uid := public.NewUserID()
	tid := public.NewTenantID()

	avatars := iamtest.NewFakeAvatarStore()
	samplePNG := iamtest.SamplePNG(32, 32, color.RGBA{R: 15, G: 120, B: 210, A: 255})
	userKey, err := avatars.NewUserKey(uid)
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}
	tenantKey, err := avatars.NewTenantKey(tid)
	if err != nil {
		t.Fatalf("NewTenantKey: %v", err)
	}
	avatars.SeedObject(userKey, samplePNG)

	stub := &stubTransportService{
		users: []public.User{{ID: uid, Email: "ada@memoh.ai", DisplayName: "Ada", AvatarObjectKey: userKey, CreatedAt: now}},
		tenants: map[public.TenantID]public.Tenant{
			tid: {ID: tid, Slug: "acme", DisplayName: "Acme", AvatarObjectKey: tenantKey, CreatedBy: uid, Status: public.TenantActive, CreatedAt: now},
		},
	}

	// Mode B (API proxy) with RFC 9110 §13.1.2 If-None-Match -> 304 Not Modified.
	svcs := stub.services(nil)
	svcs.Avatars = avatars
	proxyH := transport.New(svcs, transport.Options{
		PublicBaseURL:  "https://api.memoh.example",
		AvatarsEnabled: true,
	})
	router := httpkit.NewRouter()
	proxyH.RegisterPublic(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), router)

	file := path.Base(userKey)
	etag := `"` + file + `"`
	avatarURLPath := public.AvatarRoutePrefix + "/" + userKey

	matchHeaders := []struct {
		name   string
		values []string
	}{
		{name: "strong_exact", values: []string{etag}},
		{name: "weak_exact", values: []string{"W/" + etag}},
		{name: "wildcard", values: []string{"*"}},
		{name: "list_with_commas_in_quotes", values: []string{`"other,tag", W/` + etag + `, "third"`}},
		{name: "multiple_header_lines", values: []string{`"miss-1"`, etag}},
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, tc := range matchHeaders {
			t.Run(method+"_"+tc.name, func(t *testing.T) {
				headsBefore := avatars.HeadCalls()
				getsBefore := avatars.GetCalls()

				req := httptest.NewRequestWithContext(t.Context(), method, "http://api.local"+avatarURLPath, nil)
				for _, v := range tc.values {
					req.Header.Add("If-None-Match", v)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				if rec.Code != http.StatusNotModified {
					t.Fatalf("status = %d, want 304 (body=%s)", rec.Code, rec.Body.String())
				}
				if rec.Body.Len() != 0 {
					t.Fatalf("304 body length = %d, want 0", rec.Body.Len())
				}
				if cl := rec.Header().Get("Content-Length"); cl != "" {
					t.Fatalf("304 Content-Length = %q, want empty", cl)
				}
				if avatars.HeadCalls() != headsBefore+1 || avatars.GetCalls() != getsBefore {
					t.Fatalf("304 must call Head without Open: head=%d->%d get=%d->%d",
						headsBefore, avatars.HeadCalls(), getsBefore, avatars.GetCalls())
				}
				want304 := map[string]string{
					"ETag":                         etag,
					"Cache-Control":                "public, max-age=31536000, immutable",
					"X-Content-Type-Options":       "nosniff",
					"Content-Security-Policy":      "default-src 'none'; sandbox",
					"Cross-Origin-Resource-Policy": "cross-origin",
				}
				for k, want := range want304 {
					if got := rec.Header().Get(k); got != want {
						t.Errorf("304 header %s = %q, want %q", k, got, want)
					}
				}
			})
		}
	}

	// Mismatched or malformed If-None-Match falls through to 200 OK.
	for _, badINM := range []string{`"other.webp"`, `w/` + etag, `"unclosed`, etag + `garbage`} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+avatarURLPath, nil)
		req.Header.Set("If-None-Match", badINM)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), samplePNG) {
			t.Fatalf("GET If-None-Match=%q status=%d len=%d, want 200 full body", badINM, rec.Code, rec.Body.Len())
		}
	}

	// Deleted/missing object with matching If-None-Match (or *) MUST return 404 with Cache-Control: no-store (never 304).
	missingKey, _ := avatars.NewUserKey(public.NewUserID())
	missingETag := `"` + path.Base(missingKey) + `"`
	for _, inm := range []string{missingETag, "*"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequestWithContext(t.Context(), method, "http://api.local"+public.AvatarRoutePrefix+"/"+missingKey, nil)
			req.Header.Set("If-None-Match", inm)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assertProblemResponse(t, method+" missing If-None-Match="+inm, rec, http.StatusNotFound, public.CodeAvatarNotFound)
		}
	}

	// Head error with matching If-None-Match returns 503 with Cache-Control: no-store (never 304).
	avatars.SetHeadErr(apperr.New(apperr.KindPermissionDenied, storage.CodeAccessDenied, "head denied"))
	headErrReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.local"+avatarURLPath, nil)
	headErrReq.Header.Set("If-None-Match", etag)
	headErrRec := httptest.NewRecorder()
	router.ServeHTTP(headErrRec, headErrReq)
	avatars.SetHeadErr(nil)
	assertProblemResponse(t, "GET If-None-Match head access_denied", headErrRec, http.StatusServiceUnavailable, public.CodeStoreFailed)

	// Mode A (external CDN AvatarPublicBaseURL configured): proxy route is disabled (not registered -> 404 no-store),
	// and ConnectRPC responses emit direct CDN URLs <cdn>/<key>.
	const cdnBase = "https://avatars.memoh.example"
	cdnH := transport.New(svcs, transport.Options{
		PublicBaseURL:       "https://api.memoh.example",
		AvatarPublicBaseURL: cdnBase + "/",
		AvatarsEnabled:      true,
	})
	cdnRouter := httpkit.NewRouter()
	cdnH.RegisterPublic(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), cdnRouter)
	for _, meta := range cdnRouter.Routes() {
		if strings.HasPrefix(meta.Path, public.AvatarRoutePrefix) {
			t.Fatalf("Mode A must not register origin proxy route, found %+v", meta)
		}
	}
	headsBeforeModeA := avatars.HeadCalls()
	getsBeforeModeA := avatars.GetCalls()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		cdnRouter.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "http://api.local"+avatarURLPath, nil))
		assertProblemResponse(t, "Mode A "+method+" proxy disabled", rec, http.StatusNotFound, httpkit.CodeRouteNotFound)
	}
	if avatars.HeadCalls() != headsBeforeModeA || avatars.GetCalls() != getsBeforeModeA {
		t.Fatal("Mode A proxy miss must not touch avatar storage")
	}

	meCtx := authctx.WithContext(t.Context(), authctxtest.Customer(uid.UUID(), tid.UUID(), append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...))
	meResp, err := cdnH.Account.GetMe(meCtx, &iamv1.GetMeRequest{})
	if err != nil || meResp.GetUser().GetAvatarUrl() != cdnBase+"/"+userKey {
		t.Fatalf("Mode A GetMe avatar_url = %q (err=%v), want %q", meResp.GetUser().GetAvatarUrl(), err, cdnBase+"/"+userKey)
	}
	tenantResp, err := cdnH.Tenant.GetCurrentTenant(meCtx, &iamv1.GetCurrentTenantRequest{})
	if err != nil || tenantResp.GetTenant().GetAvatarUrl() != cdnBase+"/"+tenantKey {
		t.Fatalf("Mode A GetCurrentTenant avatar_url = %q (err=%v), want %q", tenantResp.GetTenant().GetAvatarUrl(), err, cdnBase+"/"+tenantKey)
	}
}
