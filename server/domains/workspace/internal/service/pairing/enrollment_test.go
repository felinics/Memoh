package pairing

import (
	"strings"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestNormalizeConnectOriginAndFormatCommand(t *testing.T) {
	t.Parallel()

	valid := map[string]string{
		"http://localhost:3029":   "http://localhost:3029",
		"HTTP://LOCALHOST:80/":    "http://localhost",
		"http://127.0.0.1:18080/": "http://127.0.0.1:18080",

		"https://MEMOH.EXAMPLE.COM:443/": "https://memoh.example.com",
		"https://[::1]:8443":             "https://[::1]:8443",
	}
	for raw, want := range valid {
		got, ok := normalizeConnectOrigin(raw)
		if !ok || got != want {
			t.Fatalf("normalizeConnectOrigin(%q) = (%q, %t), want (%q, true)", raw, got, ok, want)
		}
	}
	for _, bad := range []string{
		"",
		"ftp://example.com",
		"http://0.0.0.0:18080",
		"http://192.168.1.50:18080",
		"https://[::]:443",
		"https://user:pass@example.com",
		"https://example.com/path",
		"https://example.com?q=1",
		"https://example.com;id",
	} {
		if got, ok := normalizeConnectOrigin(bad); ok {
			t.Fatalf("normalizeConnectOrigin(%q) = %q, want false", bad, got)
		}
	}

	cmd := FormatOneLineConnectCommand("http://localhost:3029", "mc_enr_live_abc", "Alice's Mac", "/work/my repo", domain.OwnerScopeUser)
	want := `printf '%s\n' 'mc_enr_live_abc' | (installer=$(curl -q -fsSL --max-redirs 0 --globoff 'http://localhost:3029/connect.sh' </dev/null) && sh -c "$installer" memoh-setup --server 'http://localhost:3029' --name 'Alice'\''s Mac' --workdir '/work/my repo')`
	if cmd != want {
		t.Fatalf("FormatOneLineConnectCommand = %q, want %q", cmd, want)
	}
	ipv6Cmd := FormatOneLineConnectCommand("http://[::1]:18080", "mc_enr_live_abc", "", "", domain.OwnerScopeUser)
	if !strings.Contains(ipv6Cmd, "--server 'http://[::1]:18080'") || strings.Contains(ipv6Cmd, "--token") {
		t.Fatalf("IPv6 command = %q", ipv6Cmd)
	}
}

func TestCreateAndRedeemConnectTokenInputGuards(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	base := shared.New(shared.Deps{})
	limiter := &recordingLimiter{allowed: true}
	svc := New(Dependencies{Base: base, Environment: iampub.EnvLive, Limiter: limiter, PublicBaseURL: "http://localhost:18080"})

	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(userID, tenantID, public.PermUse))
	if _, err := svc.CreateConnectToken(ctx, tenantID, "bad\nname", "", "", ""); err == nil {
		t.Fatal("expected control character name rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.CreateConnectToken(ctx, tenantID, "", "bad\x00dir", "", ""); err == nil {
		t.Fatal("expected control character workdir rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.CreateConnectToken(ctx, tenantID, "", "", "ftp://bad.example", ""); err == nil {
		t.Fatal("expected invalid origin rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}

	// Redeem rejects identified callers and malformed tokens.
	if _, err := svc.RedeemConnectToken(ctx, "mc_enr_live_invalid", ""); err == nil {
		t.Fatal("expected identified caller rejection on redeem")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	if _, err := svc.RedeemConnectToken(t.Context(), "not-a-valid-token", ""); err == nil {
		t.Fatal("expected malformed token rejection on redeem")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}
}

func TestTeamSetupCommandsAssertTokenScope(t *testing.T) {
	t.Parallel()
	const host = "https://example.org"
	posix := FormatOneLineConnectCommand(host, "mc_enr_test", "", "", domain.OwnerScopeTenant)
	windows := powerShellCommand(host, "mc_enr_test", "", "", domain.OwnerScopeTenant)
	if !strings.HasSuffix(posix, " --scope tenant)") || !strings.HasSuffix(windows, " -Scope tenant") {
		t.Fatal("team scope was lost during command generation")
	}
}
