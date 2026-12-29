package bootstrap_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type stubActivityResolver struct {
	ac                authctx.AuthContext
	activityResult    iampub.SessionActivityResult
	activityErr       error
	returnNilRecorder bool
	resolveCalls      int
	recorderInvoked   int
}

func TestAuthCeremonyCookiesRegisteredOnPublicRouter(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.AllowLocalPlainHTTP = true
	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	var (
		gotRawCookie   string
		gotHostTicket  string
		gotLocalTicket string
	)
	spyIC := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if info, ok := connect.CallInfoForServerContext(ctx); ok {
				gotRawCookie = info.RequestHeader().Get(httpkit.HeaderCookie)
			}
			gotHostTicket = ""
			gotLocalTicket = ""
			for _, pair := range [][2]string{
				{iampub.HostMFATicketCookieName, iampub.LocalMFATicketCookieName},
				{iampub.HostSignupTicketCookieName, iampub.LocalSignupTicketCookieName},
				{iampub.HostOneTapNonceCookieName, iampub.LocalOneTapNonceCookieName},
			} {
				if v, ok := httpkit.CeremonyCookie(ctx, pair[0]); ok {
					gotHostTicket = v
				}
				if v, ok := httpkit.CeremonyCookie(ctx, pair[1]); ok {
					gotLocalTicket = v
				}
			}
			return next(ctx, spec, stream)
		}
	}
	// Mount a fresh router with the same IAM handlers + spy interceptor after EdgeMiddleware so we
	// observe the exact CeremonyCookie values captured by Router.RegisterCeremonyCookies.
	asm.PublicRegistrar.Use(spyIC)
	probeRouter := httpkit.NewRouter()
	asm.IAM.RegisterPublic(asm.PublicRegistrar, probeRouter)

	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.AllowLocalPlainHTTP = true
	handler := httpkit.EdgeMiddleware(probeRouter, edgeCfg, nil, nil)

	cases := []struct {
		name      string
		procs     []string
		hostName  string
		localName string
	}{
		{
			name: "mfa",
			procs: []string{
				iamv1connect.AuthServiceVerifyMFAChallengeProcedure,
				iamv1connect.AuthServiceBeginPasskeyMFAChallengeProcedure,
				iamv1connect.AuthServiceFinishPasskeyMFAChallengeProcedure,
			},
			hostName:  iampub.HostMFATicketCookieName,
			localName: iampub.LocalMFATicketCookieName,
		},
		{
			name: "signup",
			procs: []string{
				iamv1connect.AuthServiceGetPendingSignupProcedure,
				iamv1connect.AuthServiceCompleteSignupProcedure,
				iamv1connect.AuthServiceCancelPendingSignupProcedure,
			},
			hostName:  iampub.HostSignupTicketCookieName,
			localName: iampub.LocalSignupTicketCookieName,
		},
		{
			name: "one_tap",
			procs: []string{
				iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
				iamv1connect.AuthServiceCompleteGoogleOneTapProcedure,
			},
			hostName:  iampub.HostOneTapNonceCookieName,
			localName: iampub.LocalOneTapNonceCookieName,
		},
	}

	for _, tc := range cases {
		for _, proc := range tc.procs {
			// 1. Single TLS __Host-* ceremony cookie survives EdgeMiddleware scrubbing on POST.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://api.example.com")
			req.Header.Set(httpkit.HeaderCookie, tc.hostName+"=tok_tls")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if gotRawCookie != "" || gotHostTicket != "tok_tls" {
				t.Fatalf("%s %s single TLS cookie: status=%d rawCookie=%q host=%q", tc.name, proc, rec.Code, gotRawCookie, gotHostTicket)
			}

			// 2. Single local plain HTTP ceremony cookie also survives EdgeMiddleware scrubbing.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			reqLocal := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, strings.NewReader(`{}`))
			reqLocal.Header.Set("Content-Type", "application/json")
			reqLocal.Header.Set("Origin", "http://127.0.0.1:18080")
			reqLocal.Header.Set(httpkit.HeaderCookie, tc.localName+"=tok_local")
			recLocal := httptest.NewRecorder()
			handler.ServeHTTP(recLocal, reqLocal)
			if gotRawCookie != "" || gotLocalTicket != "tok_local" {
				t.Fatalf("%s %s single local cookie: status=%d rawCookie=%q local=%q", tc.name, proc, recLocal.Code, gotRawCookie, gotLocalTicket)
			}

			// 3. Duplicate cookie headers (len == 2) MUST be rejected and NOT captured.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, strings.NewReader(`{}`))
			reqDup.Header.Set("Content-Type", "application/json")
			reqDup.Header.Set("Origin", "https://api.example.com")
			reqDup.Header.Set(httpkit.HeaderCookie, tc.hostName+"=first; "+tc.hostName+"=second")
			recDup := httptest.NewRecorder()
			handler.ServeHTTP(recDup, reqDup)
			if gotRawCookie != "" || gotHostTicket != "" {
				t.Fatalf("%s %s duplicate cookie must be rejected: status=%d rawCookie=%q host=%q", tc.name, proc, recDup.Code, gotRawCookie, gotHostTicket)
			}
		}
	}

	// 4. Non-ceremony POST procedures do NOT capture ceremony cookies.
	gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
	reqOther := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.AuthServiceVerifyEmailOTPProcedure, strings.NewReader(`{}`))
	reqOther.Header.Set("Content-Type", "application/json")
	reqOther.Header.Set("Origin", "https://api.example.com")
	reqOther.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=tok_other")
	recOther := httptest.NewRecorder()
	handler.ServeHTTP(recOther, reqOther)
	if gotRawCookie != "" || gotHostTicket != "" {
		t.Fatalf("non-ceremony procedure must not capture signup cookie: status=%d rawCookie=%q host=%q", recOther.Code, gotRawCookie, gotHostTicket)
	}
}

func (s *stubActivityResolver) ResolveCredential(_ context.Context, _ iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	s.resolveCalls++
	if s.returnNilRecorder {
		return s.ac, nil, nil
	}
	return s.ac, func(_ context.Context) (iampub.SessionActivityResult, error) {
		s.recorderInvoked++
		return s.activityResult, s.activityErr
	}, nil
}
