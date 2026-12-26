package e2e_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestIAMSessionSlidingRenewalPostgres18(t *testing.T) {
	t.Run("tls_sliding_renewal_tail_clamp_passive_exclusions_and_negative_cache", func(t *testing.T) {
		ctx := t.Context()
		app := harness.StartOSSApp(
			t,
			harness.WithMemoryMailer(),
			harness.WithWorker(),
			harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
				cfg.IAM.SessionIdleTTLHours = 24
				cfg.IAM.SessionMaxTTLHours = 48
			}),
		)
		pg := app.OpenMigrator(t)
		internalSrv := httptest.NewServer(app.Servers.InternalRPC.Handler)
		t.Cleanup(internalSrv.Close)
		internalClient := iamauthzv1connect.NewAuthzServiceClient(rpckit.NewClient(internalSrv.Client(), internalSrv.URL))

		owner := harness.NewBrowser(t, app.Public)
		const email = "sliding-owner@example.com"
		signed := harness.LoginWithMailer(t, owner, app.Mailer, email, "")
		if signed.GetUser().GetId() == "" {
			t.Fatal("expected logged-in user")
		}
		rawToken := browserSessionCookieValue(t, owner, iampub.HostSessionCookieName)
		digest := crypto.SHA256Sum(rawToken)

		initExp, absExp := querySessionBounds(t, pg, digest[:])
		if !absExp.After(initExp) || absExp.Sub(initExp) < 23*time.Hour {
			t.Fatalf("expected absolute_expires_at (~48h) > expires_at (~24h), got exp=%v abs=%v", initExp, absExp)
		}

		// 1. Steady-state GetMe (elapsed < step=6h) emits NO Set-Cookie and does NOT alter expires_at.
		steadyCtx, steadyInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, err := owner.GetMe(steadyCtx, &iamv1.GetMeRequest{}); err != nil {
			t.Fatalf("steady GetMe: %v", err)
		}
		if cookies := parseSetCookies(steadyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 0 {
			t.Fatalf("expected zero Set-Cookie on steady-state request, got %+v", cookies)
		}
		afterSteadyExp, _ := querySessionBounds(t, pg, digest[:])
		if !afterSteadyExp.Equal(initExp) {
			t.Fatalf("steady-state request altered expires_at from %v to %v", initExp, afterSteadyExp)
		}

		// Backdate expires_at to now + 17h so desired (now + 24h) >= expires_at + step (6h).
		dueExp := time.Now().UTC().Add(17 * time.Hour).Truncate(time.Microsecond)
		if _, err := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1 WHERE token_sha256 = $2`, dueExp, digest[:]); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}

		// 2. Passive polling RPC (NotificationService/GetUnreadCount) MUST NOT renew expires_at or emit Set-Cookie.
		notifClient := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(owner.Client, app.Public.URL))
		unreadCtx, unreadInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, err := notifClient.GetUnreadCount(unreadCtx, &notificationsv1.GetUnreadCountRequest{}); err != nil {
			t.Fatalf("GetUnreadCount: %v", err)
		}
		if cookies := parseSetCookies(unreadInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 0 {
			t.Fatalf("GetUnreadCount unexpectedly emitted Set-Cookie: %+v", cookies)
		}
		if exp, _ := querySessionBounds(t, pg, digest[:]); !exp.Equal(dueExp) {
			t.Fatalf("GetUnreadCount unexpectedly renewed expires_at from %v to %v", dueExp, exp)
		}

		// 3. Explicit X-Memoh-Session-Activity: passive header MUST suppress renewal on an otherwise active RPC.
		passiveCtx, passiveInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		passiveInfo.RequestHeader().Set(httpkit.HeaderSessionActivity, httpkit.SessionActivityPassive)
		if _, err := owner.GetMe(passiveCtx, &iamv1.GetMeRequest{}); err != nil {
			t.Fatalf("passive GetMe: %v", err)
		}
		if cookies := parseSetCookies(passiveInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 0 {
			t.Fatalf("passive-header GetMe unexpectedly emitted Set-Cookie: %+v", cookies)
		}
		if exp, _ := querySessionBounds(t, pg, digest[:]); !exp.Equal(dueExp) {
			t.Fatalf("passive-header GetMe unexpectedly renewed expires_at from %v to %v", dueExp, exp)
		}

		// 4. Internal :19090 AuthzService/ResolveAccess MUST NEVER renew expires_at.
		intCtx, cancelInt := context.WithTimeout(ctx, 5*time.Second)
		defer cancelInt()
		authzCtx, authzInfo := connect.NewClientContext(intCtx)
		authzInfo.RequestHeader().Set("X-Memoh-Internal-Token", app.Stack.API.InternalRPC.SharedSecret.ExposeSecret())
		authzResp, err := internalClient.ResolveAccess(authzCtx, &iamauthzv1.ResolveAccessRequest{
			BearerToken:    rawToken,
			CredentialKind: string(authctx.CredentialSession),
		})
		if err != nil || !authzResp.GetValid() || !authzResp.GetAllowed() {
			t.Fatalf("ResolveAccess(session) = (%+v, %v)", authzResp, err)
		}
		if exp, _ := querySessionBounds(t, pg, digest[:]); !exp.Equal(dueExp) {
			t.Fatalf("ResolveAccess unexpectedly renewed expires_at from %v to %v", dueExp, exp)
		}

		// 4b. Handler-level 403 (e.g. BeginEmailChange without fresh step-up -> iam.step_up_required)
		// MUST NOT mutate DB expires_at or emit Set-Cookie, so the subsequent 200 OK still renews both DB and cookie in lockstep.
		expiredStepUp := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
		if _, stepErr := pg.Exec(ctx, `UPDATE iam_sessions SET step_up_verified_at = $1 WHERE token_sha256 = $2`, expiredStepUp, digest[:]); stepErr != nil {
			t.Fatalf("expire step-up window: %v", stepErr)
		}
		denyCtx, denyInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		_, denyErr := owner.BeginEmailChange(denyCtx, &iamv1.BeginEmailChangeRequest{NewEmail: "denied-no-stepup@example.net"})
		harness.AssertCode(t, denyErr, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
		if cookies := parseSetCookies(denyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 0 {
			t.Fatalf("handler-level 403 unexpectedly emitted Set-Cookie: %+v", cookies)
		}
		if exp, _ := querySessionBounds(t, pg, digest[:]); !exp.Equal(dueExp) {
			t.Fatalf("handler-level 403 unexpectedly renewed DB expires_at from %v to %v", dueExp, exp)
		}

		// 5. Active GetMe renews expires_at, preserves absolute_expires_at, refreshes __Host-memoh_sid cookie, and sets Cache-Control: no-store.
		renewCtx, renewInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, renewErr := owner.GetMe(renewCtx, &iamv1.GetMeRequest{}); renewErr != nil {
			t.Fatalf("active GetMe renewal: %v", renewErr)
		}
		renewedExp, afterRenewAbs := querySessionBounds(t, pg, digest[:])
		if !renewedExp.After(dueExp.Add(5*time.Hour)) || !afterRenewAbs.Equal(absExp) {
			t.Fatalf("expected expires_at renewed near now+24h and absolute_expires_at unchanged, got exp=%v abs=%v (want abs=%v)", renewedExp, afterRenewAbs, absExp)
		}
		if cc := renewInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
			t.Fatalf("renewed response Cache-Control = %q, want %q", cc, httpkit.CacheControlNoStore)
		}
		refreshedCookies := parseSetCookies(renewInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))
		if len(refreshedCookies) != 1 {
			t.Fatalf("expected 1 refreshed TLS Set-Cookie, got %+v", refreshedCookies)
		}
		ck := refreshedCookies[0]
		if ck.Name != iampub.HostSessionCookieName || ck.Value != rawToken || !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" {
			t.Fatalf("unexpected refreshed TLS cookie: %+v", ck)
		}
		if diff := ck.Expires.Sub(renewedExp.Truncate(time.Second)); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("refreshed cookie Expires = %v, want ~%v", ck.Expires, renewedExp)
		}

		// 6. Tail clamp: when absolute_expires_at is closer than now+idle, expires_at clamps to exact absolute_expires_at and then stops permanently.
		tailExp := time.Now().UTC().Add(10 * time.Hour).Truncate(time.Microsecond)
		tailAbs := time.Now().UTC().Add(12 * time.Hour).Truncate(time.Microsecond)
		if _, tailUpdErr := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1, absolute_expires_at = $2 WHERE token_sha256 = $3`, tailExp, tailAbs, digest[:]); tailUpdErr != nil {
			t.Fatalf("set tail clamp bounds: %v", tailUpdErr)
		}
		clampCtx, clampInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, clampErr := owner.GetMe(clampCtx, &iamv1.GetMeRequest{}); clampErr != nil {
			t.Fatalf("tail-clamp GetMe: %v", clampErr)
		}
		clampedExp, _ := querySessionBounds(t, pg, digest[:])
		if !clampedExp.Equal(tailAbs) {
			t.Fatalf("tail clamp expires_at = %v, want exact absolute_expires_at %v", clampedExp, tailAbs)
		}
		if cookies := parseSetCookies(clampInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 1 {
			t.Fatalf("expected 1 Set-Cookie on tail clamp renewal, got %+v", cookies)
		}

		postClampCtx, postClampInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, postClampErr := owner.GetMe(postClampCtx, &iamv1.GetMeRequest{}); postClampErr != nil {
			t.Fatalf("post-clamp GetMe: %v", postClampErr)
		}
		if cookies := parseSetCookies(postClampInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)); len(cookies) != 0 {
			t.Fatalf("expected zero Set-Cookie once expires_at == absolute_expires_at, got %+v", cookies)
		}

		// 7. ConfirmEmailChange has skip_session_renewal=true and preserves the locked session's expires_at
		// without extending it or recomputing from created_at + config (even if created_at is older than SessionMaxTTLHours).
		now := time.Now().UTC().Truncate(time.Microsecond)
		preservedExp := now.Add(10 * time.Hour)
		preservedAbs := now.Add(48 * time.Hour)
		oldCreated := now.Add(-72 * time.Hour)
		if _, prepErr := pg.Exec(ctx, `UPDATE iam_sessions SET created_at = $1, expires_at = $2, absolute_expires_at = $3, step_up_verified_at = $4 WHERE token_sha256 = $5`,
			oldCreated, preservedExp, preservedAbs, now, digest[:]); prepErr != nil {
			t.Fatalf("prepare email change session: %v", prepErr)
		}
		const newEmail = "sliding-owner-moved@example.net"
		beforeMail := app.Mailer.Count()
		beginResp, beginErr := owner.BeginEmailChange(harness.BrowserContext(ctx, owner), &iamv1.BeginEmailChangeRequest{NewEmail: newEmail})
		beginOut := harness.Must(t, beginResp, beginErr)
		verifyCode := app.Mailer.WaitEmailChangeConfirm(t, beforeMail, newEmail).VerifyCode

		// Restore preservedExp right before ConfirmEmailChange so ConfirmEmailChange itself would be renewal-due if skip_session_renewal were missing.
		if _, restoreErr := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1 WHERE token_sha256 = $2`, preservedExp, digest[:]); restoreErr != nil {
			t.Fatalf("restore preserved expires_at: %v", restoreErr)
		}
		confirmCtx, confirmInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, confirmErr := owner.ConfirmEmailChange(confirmCtx, &iamv1.ConfirmEmailChangeRequest{
			RequestId:    beginOut.GetRequestId(),
			NewEmailCode: verifyCode,
		}); confirmErr != nil {
			t.Fatalf("ConfirmEmailChange: %v", confirmErr)
		}
		rotCookies := parseSetCookies(confirmInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))
		if len(rotCookies) != 1 || rotCookies[0].Name != iampub.HostSessionCookieName || rotCookies[0].Value == rawToken {
			t.Fatalf("expected exactly 1 rotated __Host-memoh_sid cookie without duplicate renewal cookie, got %+v", rotCookies)
		}
		if diff := rotCookies[0].Expires.Sub(preservedExp.Truncate(time.Second)); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("ConfirmEmailChange cookie Expires = %v, want preserved %v", rotCookies[0].Expires, preservedExp)
		}
		rotatedDigest := crypto.SHA256Sum(rotCookies[0].Value)
		if expAfterConfirm, _ := querySessionBounds(t, pg, rotatedDigest[:]); !expAfterConfirm.Equal(preservedExp) {
			t.Fatalf("ConfirmEmailChange mutated expires_at to %v, want preserved %v", expAfterConfirm, preservedExp)
		}

		// 8. Expired session triggers negative cache on first unauthenticated request.
		secondBrowser := harness.NewBrowser(t, app.Public)
		harness.LoginWithMailer(t, secondBrowser, app.Mailer, newEmail, "")
		expTok := browserSessionCookieValue(t, secondBrowser, iampub.HostSessionCookieName)
		expDigest := crypto.SHA256Sum(expTok)
		past := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		if _, expireErr := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1, absolute_expires_at = $1 WHERE token_sha256 = $2`, past, expDigest[:]); expireErr != nil {
			t.Fatalf("expire second session: %v", expireErr)
		}
		_, firstExpErr := secondBrowser.GetMe(harness.BrowserContext(ctx, secondBrowser), &iamv1.GetMeRequest{})
		harness.AssertCode(t, firstExpErr, connect.CodeUnauthenticated, authctx.CodeUnauthenticated)
		// Prove the in-process negative cache cached the expired digest: even if the row is artificially
		// resurrected in PostgreSQL, a repeat call within the 15s negative-cache window still sheds DB
		// lookup and fails unauthenticated.
		future := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
		if _, reviveErr := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1, absolute_expires_at = $1 WHERE token_sha256 = $2`, future, expDigest[:]); reviveErr != nil {
			t.Fatalf("revive expired session row: %v", reviveErr)
		}
		_, secondExpErr := secondBrowser.GetMe(harness.BrowserContext(ctx, secondBrowser), &iamv1.GetMeRequest{})
		harness.AssertCode(t, secondExpErr, connect.CodeUnauthenticated, authctx.CodeUnauthenticated)
	})

	t.Run("local_plain_http_dual_cookie_refresh", func(t *testing.T) {
		ctx := t.Context()
		app := harness.StartOSSApp(
			t,
			harness.WithPlainHTTP(),
			harness.WithMemoryMailer(),
			harness.WithWorker(),
			harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
				cfg.IAM.SessionIdleTTLHours = 24
				cfg.IAM.SessionMaxTTLHours = 48
			}),
		)
		pg := app.OpenMigrator(t)

		owner := harness.NewBrowser(t, app.Public)
		challenge := harness.ChallengeWithMailer(t, owner, app.Mailer, "sliding-local@example.com", "")
		verifyResp, verifyErr := owner.VerifyEmailOTP(harness.BrowserContext(ctx, owner), challenge)
		if verified := harness.Must(t, verifyResp, verifyErr); verified.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
			t.Fatalf("plain HTTP VerifyEmailOTP outcome = %v, want AUTHENTICATED", verified.GetOutcome())
		}
		rawToken := browserSessionCookieValue(t, owner, iampub.LocalSessionCookieName)
		digest := crypto.SHA256Sum(rawToken)

		dueExp := time.Now().UTC().Add(17 * time.Hour).Truncate(time.Microsecond)
		if _, err := pg.Exec(ctx, `UPDATE iam_sessions SET expires_at = $1 WHERE token_sha256 = $2`, dueExp, digest[:]); err != nil {
			t.Fatalf("backdate local expires_at: %v", err)
		}

		renewCtx, renewInfo := connect.NewClientContext(harness.BrowserContext(ctx, owner))
		if _, err := owner.GetMe(renewCtx, &iamv1.GetMeRequest{}); err != nil {
			t.Fatalf("local GetMe renewal: %v", err)
		}
		if cc := renewInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
			t.Fatalf("local renewed Cache-Control = %q, want %q", cc, httpkit.CacheControlNoStore)
		}
		cookies := parseSetCookies(renewInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))
		if len(cookies) != 2 {
			t.Fatalf("expected 2 Set-Cookie headers on LocalPlainHTTP renewal (refresh local + clear __Host), got %+v", cookies)
		}
		var localCk, hostCk *http.Cookie
		for _, ck := range cookies {
			switch ck.Name {
			case iampub.LocalSessionCookieName:
				localCk = ck
			case iampub.HostSessionCookieName:
				hostCk = ck
			}
		}
		if localCk == nil || localCk.Value != rawToken || localCk.Secure || !localCk.HttpOnly || localCk.SameSite != http.SameSiteLaxMode || !localCk.Expires.After(dueExp.Add(5*time.Hour)) {
			t.Fatalf("unexpected refreshed local cookie: %+v", localCk)
		}
		if hostCk == nil || hostCk.Value != "" || !hostCk.Secure || hostCk.MaxAge != -1 {
			t.Fatalf("expected shadowing __Host cookie clear on local renewal, got %+v", hostCk)
		}
	})
}

func browserSessionCookieValue(t *testing.T, b harness.Browser, name string) string {
	t.Helper()
	for _, ck := range b.Cookies.Cookies(b.Origin) {
		if ck.Name == name && strings.TrimSpace(ck.Value) != "" {
			return ck.Value
		}
	}
	t.Fatalf("session cookie %q not found in jar: %+v", name, b.Cookies.Cookies(b.Origin))
	return ""
}

func querySessionBounds(t *testing.T, pg *pgx.Conn, digest []byte) (time.Time, time.Time) {
	t.Helper()
	var expiresAt, absoluteExpiresAt time.Time
	if err := pg.QueryRow(t.Context(), `SELECT expires_at, absolute_expires_at FROM iam_sessions WHERE token_sha256 = $1`, digest).Scan(&expiresAt, &absoluteExpiresAt); err != nil {
		t.Fatalf("query session bounds: %v", err)
	}
	return expiresAt.UTC(), absoluteExpiresAt.UTC()
}

func parseSetCookies(headers []string) []*http.Cookie {
	if len(headers) == 0 {
		return nil
	}
	return (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: headers}}).Cookies()
}
