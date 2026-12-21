package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestWithAuthCeremonyCookiesEdgeScrubSingleAndDuplicateRejection(t *testing.T) {
	t.Parallel()

	signupProcedures := []string{
		iamv1connect.AuthServiceGetPendingSignupProcedure,
		iamv1connect.AuthServiceCompleteSignupProcedure,
		iamv1connect.AuthServiceCancelPendingSignupProcedure,
	}

	var gotRawCookie string
	var gotHostTicket string
	var gotLocalTicket string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawCookie = r.Header.Get(httpkit.HeaderCookie)
		gotHostTicket, _ = httpkit.CeremonyCookie(r.Context(), iampub.HostSignupTicketCookieName)
		gotLocalTicket, _ = httpkit.CeremonyCookie(r.Context(), iampub.LocalSignupTicketCookieName)
		w.WriteHeader(http.StatusOK)
	})

	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.AllowLocalPlainHTTP = true
	handler := withAuthCeremonyCookies(httpkit.EdgeMiddleware(inner, edgeCfg, nil, nil))

	for _, proc := range signupProcedures {
		// 1. Single __Host-memoh_signup_ticket cookie survives EdgeMiddleware scrubbing on POST.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		req.Header.Set("Origin", "https://api.example.com")
		req.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_single_tls")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "mc_sgt_single_tls" {
			t.Fatalf("%s single TLS cookie: status=%d rawCookie=%q host=%q", proc, rec.Code, gotRawCookie, gotHostTicket)
		}

		// 2. Single local plain HTTP memoh_signup_ticket cookie also survives EdgeMiddleware scrubbing.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqLocal := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, nil)
		reqLocal.Header.Set("Origin", "http://127.0.0.1:18080")
		reqLocal.Header.Set(httpkit.HeaderCookie, iampub.LocalSignupTicketCookieName+"=mc_sgt_single_local")
		recLocal := httptest.NewRecorder()
		handler.ServeHTTP(recLocal, reqLocal)
		if recLocal.Code != http.StatusOK || gotRawCookie != "" || gotLocalTicket != "mc_sgt_single_local" {
			t.Fatalf("%s single local cookie: status=%d rawCookie=%q local=%q", proc, recLocal.Code, gotRawCookie, gotLocalTicket)
		}

		// 3. Duplicate cookie headers (len == 2) MUST be rejected and NOT captured into CeremonyCookie context.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqDup.Header.Set("Origin", "https://api.example.com")
		reqDup.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_first; "+iampub.HostSignupTicketCookieName+"=mc_sgt_second")
		recDup := httptest.NewRecorder()
		handler.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
			t.Fatalf("%s duplicate cookie must be rejected: status=%d rawCookie=%q host=%q", proc, recDup.Code, gotRawCookie, gotHostTicket)
		}

		// 4. GET requests NEVER capture signup ceremony cookies.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqGet := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com"+proc, nil)
		reqGet.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_get_ignored")
		recGet := httptest.NewRecorder()
		handler.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
			t.Fatalf("%s GET must not capture signup cookie: status=%d rawCookie=%q host=%q", proc, recGet.Code, gotRawCookie, gotHostTicket)
		}
	}

	// 5. Non-ceremony POST procedures do NOT capture signup ceremony cookies.
	gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
	reqOther := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.AuthServiceVerifyEmailOTPProcedure, nil)
	reqOther.Header.Set("Origin", "https://api.example.com")
	reqOther.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_other_ignored")
	recOther := httptest.NewRecorder()
	handler.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
		t.Fatalf("non-ceremony procedure must not capture signup cookie: status=%d rawCookie=%q host=%q", recOther.Code, gotRawCookie, gotHostTicket)
	}

	// 6. Google One Tap ceremony procedures capture __Host-memoh_one_tap_nonce / memoh_one_tap_nonce before edge scrubbing.
	var gotHostOneTap, gotLocalOneTap string
	oneTapInner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawCookie = r.Header.Get(httpkit.HeaderCookie)
		gotHostOneTap, _ = httpkit.CeremonyCookie(r.Context(), iampub.HostOneTapNonceCookieName)
		gotLocalOneTap, _ = httpkit.CeremonyCookie(r.Context(), iampub.LocalOneTapNonceCookieName)
		w.WriteHeader(http.StatusOK)
	})
	oneTapHandler := withAuthCeremonyCookies(httpkit.EdgeMiddleware(oneTapInner, edgeCfg, nil, nil))
	for _, proc := range []string{
		iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
		iamv1connect.AuthServiceCompleteGoogleOneTapProcedure,
	} {
		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqTLS := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqTLS.Header.Set("Origin", "https://api.example.com")
		reqTLS.Header.Set(httpkit.HeaderCookie, iampub.HostOneTapNonceCookieName+"=secret-tls")
		recTLS := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recTLS, reqTLS)
		if recTLS.Code != http.StatusOK || gotRawCookie != "" || gotHostOneTap != "secret-tls" {
			t.Fatalf("%s TLS one-tap cookie: status=%d rawCookie=%q host=%q", proc, recTLS.Code, gotRawCookie, gotHostOneTap)
		}

		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqLoc := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, nil)
		reqLoc.Header.Set("Origin", "http://127.0.0.1:18080")
		reqLoc.Header.Set(httpkit.HeaderCookie, iampub.LocalOneTapNonceCookieName+"=secret-local")
		recLoc := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recLoc, reqLoc)
		if recLoc.Code != http.StatusOK || gotRawCookie != "" || gotLocalOneTap != "secret-local" {
			t.Fatalf("%s local one-tap cookie: status=%d rawCookie=%q local=%q", proc, recLoc.Code, gotRawCookie, gotLocalOneTap)
		}

		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqDup.Header.Set("Origin", "https://api.example.com")
		reqDup.Header.Set(httpkit.HeaderCookie, iampub.HostOneTapNonceCookieName+"=first; "+iampub.HostOneTapNonceCookieName+"=second")
		recDup := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusOK || gotRawCookie != "" || gotHostOneTap != "" {
			t.Fatalf("%s duplicate one-tap cookie must be rejected: status=%d rawCookie=%q host=%q", proc, recDup.Code, gotRawCookie, gotHostOneTap)
		}
	}
}
