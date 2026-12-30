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

	cmd, err := FormatOneLineConnectCommand("http://localhost:3029", "/work/my repo", domain.OwnerScopeUser)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand: %v", err)
	}
	want := `npm install -g --include=optional --ignore-scripts @felinics/memoh@latest && memoh setup --server 'http://localhost:3029' --workdir '/work/my repo'`
	if cmd != want {
		t.Fatalf("FormatOneLineConnectCommand = %q, want %q", cmd, want)
	}
	ipv6Cmd, err := FormatOneLineConnectCommand("http://[::1]:18080", "", domain.OwnerScopeUser)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand IPv6: %v", err)
	}
	if !strings.Contains(ipv6Cmd, "--server 'http://[::1]:18080'") || strings.Contains(ipv6Cmd, "--token") || strings.Contains(ipv6Cmd, "mc_enr_") {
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
	for _, badName := range []string{"bad\nname", "mc_enr_live_secret", "prefix mc_wk_live_secret"} {
		if _, err := svc.CreateConnectToken(ctx, tenantID, badName, "", "", ""); err == nil {
			t.Fatalf("expected name rejection for %q", badName)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		}
		if _, err := svc.BuildAgentConnectGuide(ctx, tenantID, userID, badName, ""); err == nil {
			t.Fatalf("expected agent guide name rejection for %q", badName)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		}
	}
	for _, badDir := range []string{"bad\x00dir", "/tmp/mc_enr_secret", "/tmp/mc_wk_secret"} {
		if _, err := svc.CreateConnectToken(ctx, tenantID, "", badDir, "", ""); err == nil {
			t.Fatalf("expected workdir rejection for %q", badDir)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		}
		if _, err := svc.BuildAgentConnectGuide(ctx, tenantID, userID, "", badDir); err == nil {
			t.Fatalf("expected agent guide workdir rejection for %q", badDir)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		}
	}
	if _, err := svc.CreateConnectToken(ctx, tenantID, "", "", "ftp://bad.example", ""); err == nil {
		t.Fatal("expected invalid origin rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.BuildAgentConnectGuide(ctx, uuid.Nil(), userID, "", ""); err == nil {
		t.Fatal("expected nil tenant rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	if sanitizeFallbackName("host-mc_enr_abc") != "" || sanitizeFallbackName("host-mc_wk_abc") != "" {
		t.Fatal("fallback name accepted secret marker")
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
	posix, err := FormatOneLineConnectCommand(host, "", domain.OwnerScopeTenant)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand: %v", err)
	}
	windows, err := powerShellCommand(host, "", domain.OwnerScopeTenant)
	if err != nil {
		t.Fatalf("powerShellCommand: %v", err)
	}
	if !strings.HasSuffix(posix, " --scope tenant") || !strings.HasSuffix(windows, " --scope tenant }") {
		t.Fatalf("team scope was lost during command generation: posix=%q windows=%q", posix, windows)
	}
}
