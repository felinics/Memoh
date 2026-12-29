package pairing

import (
	"strings"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func TestNormalizeConnectOriginAndFormatCommand(t *testing.T) {
	t.Parallel()

	valid := map[string]string{
		"http://localhost:3029":          "http://localhost:3029",
		"HTTP://LOCALHOST:80/":           "http://localhost",
		"http://127.0.0.1:18080/":        "http://127.0.0.1:18080",
		"http://192.168.1.50:18080":      "http://192.168.1.50:18080",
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

	cmd := FormatOneLineConnectCommand("http://localhost:3029", "mc_enr_live_abc", "Alice's Mac", "/work/my repo")
	want := "curl -fsSL 'http://localhost:3029/connect.sh' | sh -s -- --server 'http://localhost:3029' --token mc_enr_live_abc --name 'Alice'\\''s Mac' --workdir '/work/my repo'"
	if cmd != want {
		t.Fatalf("FormatOneLineConnectCommand = %q, want %q", cmd, want)
	}
	ipv6Cmd := FormatOneLineConnectCommand("http://[::1]:18080", "mc_enr_live_abc", "", "")
	if !strings.Contains(ipv6Cmd, "--server 'http://[::1]:18080' --token mc_enr_live_abc") {
		t.Fatalf("IPv6 command = %q", ipv6Cmd)
	}
}

func TestCreateAndRedeemConnectTokenInputGuards(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	fl := flags.NewStore(nil, []flags.ReleaseRule{
		{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, AllowTenantIDs: []uuid.UUID{tenantID}},
	})
	base := shared.New(shared.Deps{Flags: fl})
	limiter := &recordingLimiter{allowed: true}
	svc := New(base, &fakeTenants{}, iampub.EnvLive, limiter)
	svc.SetConnectOptions(nil, "http://localhost:18080")

	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(userID, tenantID, public.PermUse))
	if _, err := svc.CreateConnectToken(ctx, tenantID, "bad\nname", "", ""); err == nil {
		t.Fatal("expected control character name rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.CreateConnectToken(ctx, tenantID, "", "bad\x00dir", ""); err == nil {
		t.Fatal("expected control character workdir rejection")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.CreateConnectToken(ctx, tenantID, "", "", "ftp://bad.example"); err == nil {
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
