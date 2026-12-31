package pairing

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func testInstallTarget() clientdist.InstallTarget {
	return clientdist.InstallTarget{
		BaseURL:          "https://releases.example.test/cli",
		Version:          "2.3.4",
		POSIXScriptSHA:   strings.Repeat("a", 64),
		WindowsScriptSHA: strings.Repeat("b", 64),
	}
}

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

	target := testInstallTarget()
	cmd, err := FormatOneLineConnectCommand(target, "http://localhost:3029", "/work/my repo", domain.OwnerScopeUser)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand: %v", err)
	}
	if !strings.Contains(cmd, target.BaseURL+"/install-2.3.4.sh") ||
		!strings.Contains(cmd, target.POSIXScriptSHA) ||
		!strings.Contains(cmd, "--server 'http://localhost:3029' --workdir '/work/my repo'") ||
		strings.Contains(cmd, "npm") ||
		strings.Contains(cmd, "@felinics/memoh") {
		t.Fatalf("FormatOneLineConnectCommand = %q", cmd)
	}
	ipv6Cmd, err := FormatOneLineConnectCommand(target, "http://[::1]:18080", "", domain.OwnerScopeUser)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand IPv6: %v", err)
	}
	if !strings.Contains(ipv6Cmd, "--server 'http://[::1]:18080'") || strings.Contains(ipv6Cmd, "--token") || strings.Contains(ipv6Cmd, "mc_enr_") {
		t.Fatalf("IPv6 command = %q", ipv6Cmd)
	}
}

func TestEnrollmentInputGuards(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	base := shared.New(shared.Deps{})
	limiter := &recordingLimiter{allowed: true}
	svc := New(Dependencies{
		Base:          base,
		Environment:   iampub.EnvLive,
		Limiter:       limiter,
		PublicBaseURL: "http://localhost:18080",
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			return testInstallTarget(), nil
		},
	})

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
	if _, err := svc.RedeemWorkspaceEnrollment(ctx, "mc_enr_live_invalid", "", domain.OwnerScopeUser, uuid.NewV7()); err == nil {
		t.Fatal("expected identified caller rejection on redeem")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	if _, err := svc.RedeemWorkspaceEnrollment(t.Context(), "not-a-valid-token", "", domain.OwnerScopeUser, uuid.NewV7()); err == nil {
		t.Fatal("expected malformed token rejection on redeem")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}
	_, err := svc.RedeemWorkspaceEnrollment(t.Context(), "invalid", "", domain.OwnerScopeUser, uuid.Nil())
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.RedeemWorkspaceEnrollment(t.Context(), "invalid", "", "", uuid.NewV7())
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}

func TestEnrollmentWaitsForCompatibleManifest(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), member, tenant, public.PermUse)
	manifest := func(version string) []byte {
		return newTestManifestJSON(t, clientdist.ChannelSnapshot, version, "0", strings.Repeat("a", 64), strings.Repeat("b", 64))
	}
	old, current := manifest("0.0.2-SNAPSHOT.10"), manifest("0.0.2-SNAPSHOT.11")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			_, _ = w.Write(old)
		} else {
			_, _ = w.Write(current)
		}
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	tx := dbtest.NewFakeTransactor()
	svc := New(Dependencies{
		Base: shared.New(shared.Deps{
			Now: func() time.Time { return now }, TenantTx: tx, Store: store.New(), Members: receiptMember{use: true},
		}),
		Environment: iampub.EnvTest, Limiter: &recordingLimiter{allowed: true},
		PublicBaseURL: "https://example.org", ClientDownloadBaseURL: srv.URL,
	})
	issued, err := svc.CreateConnectToken(ctx, tenant, "", "", "", domain.OwnerScopeUser)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
	if issued != (IssuedConnectToken{}) || len(tx.WriteCalls) != 0 {
		t.Fatal("outdated installer must block issuance before the enrollment transaction")
	}
	guide, err := svc.BuildAgentConnectGuide(ctx, tenant, member, "", "")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
	if guide != (AgentConnectGuide{}) || hits.Load() != 1 {
		t.Fatal("cached outdated installer must not produce a guide")
	}
	now = now.Add(defaultReleaseCacheTTL)
	guide, err = svc.BuildAgentConnectGuide(ctx, tenant, member, "", "")
	if err != nil || hits.Load() != 2 || !strings.Contains(guide.Command, "install-0.0.2-SNAPSHOT.11.sh") ||
		!strings.Contains(guide.PowerShellCommand, "install-0.0.2-SNAPSHOT.11.ps1") {
		t.Fatalf("expected updated guide after refresh, got %+v, %v", guide, err)
	}
}

func TestCreateConnectTokenFailsBeforeEnrollmentWhenReleaseUnavailable(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	sentinel := errors.New("release metadata unavailable")
	var called atomic.Int32
	svc := New(Dependencies{
		Base:          shared.New(shared.Deps{}),
		Environment:   iampub.EnvLive,
		Limiter:       &recordingLimiter{allowed: true},
		PublicBaseURL: "https://example.org",
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			called.Add(1)
			return clientdist.InstallTarget{}, sentinel
		},
	})
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(userID, tenantID, public.PermUse))
	_, err := svc.CreateConnectToken(ctx, tenantID, "box", "", "", domain.OwnerScopeUser)
	if !errors.Is(err, sentinel) {
		t.Fatalf("CreateConnectToken err = %v, want %v", err, sentinel)
	}
	if called.Load() != 1 {
		t.Fatalf("expected 1 resolver call before enrollment creation, got %d", called.Load())
	}
}

func newTestManifestJSON(t *testing.T, channel, version, clientRelease, posixSHA, winSHA string) []byte {
	t.Helper()
	manifest := clientdist.Manifest{
		Schema:        clientdist.SchemaVersion,
		Product:       clientdist.ProductName,
		Channel:       channel,
		Version:       version,
		ClientRelease: clientRelease,
		Commit:        strings.Repeat("1", 40),
		Artifacts: map[string]clientdist.Artifact{
			"darwin-amd64":  {File: "memoh-" + version + "-darwin-amd64", Size: 100, SHA256: strings.Repeat("2", 64)},
			"darwin-arm64":  {File: "memoh-" + version + "-darwin-arm64", Size: 100, SHA256: strings.Repeat("3", 64)},
			"linux-amd64":   {File: "memoh-" + version + "-linux-amd64", Size: 100, SHA256: strings.Repeat("4", 64)},
			"linux-arm64":   {File: "memoh-" + version + "-linux-arm64", Size: 100, SHA256: strings.Repeat("5", 64)},
			"windows-amd64": {File: "memoh-" + version + "-windows-amd64.exe", Size: 100, SHA256: strings.Repeat("6", 64)},
			"windows-arm64": {File: "memoh-" + version + "-windows-arm64.exe", Size: 100, SHA256: strings.Repeat("7", 64)},
		},
		Installers: clientdist.Installers{
			POSIX:      clientdist.Artifact{File: "install-" + version + ".sh", Size: 20, SHA256: posixSHA},
			PowerShell: clientdist.Artifact{File: "install-" + version + ".ps1", Size: 20, SHA256: winSHA},
		},
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return rawManifest
}

func startTestLatestServer(t *testing.T, status int, body []byte) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/cli/latest.json" {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/cli", &hits
}

func TestDefaultReleaseResolverFetchesAndCachesRelease(t *testing.T) {
	t.Parallel()
	posixSHA := strings.Repeat("a", 64)
	winSHA := strings.Repeat("b", 64)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		channel       string
		version       string
		clientRelease string
	}{
		{name: "stable", channel: clientdist.ChannelStable, version: "2.3.4", clientRelease: "2000003000004"},
		{name: "snapshot", channel: clientdist.ChannelSnapshot, version: "2.3.4-SNAPSHOT.20261230.1", clientRelease: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawManifest := newTestManifestJSON(t, tc.channel, tc.version, tc.clientRelease, posixSHA, winSHA)
			baseURL, hits := startTestLatestServer(t, http.StatusOK, rawManifest)
			svc := New(Dependencies{
				Base:                  shared.New(shared.Deps{Now: func() time.Time { return now }}),
				Environment:           iampub.EnvTest,
				ClientDownloadBaseURL: baseURL,
			})
			first, err := svc.resolveInstallTarget(t.Context())
			if err != nil {
				t.Fatalf("first resolveInstallTarget: %v", err)
			}
			second, err := svc.resolveInstallTarget(t.Context())
			if err != nil {
				t.Fatalf("second resolveInstallTarget: %v", err)
			}
			if first != second || first.BaseURL != baseURL || first.Version != tc.version || first.POSIXScriptSHA != posixSHA || first.WindowsScriptSHA != winSHA {
				t.Fatalf("unexpected resolved targets: first=%+v second=%+v", first, second)
			}
			if hits.Load() != 1 {
				t.Fatalf("expected single cached latest fetch, got %d", hits.Load())
			}
			posix, err := FormatOneLineConnectCommand(first, "https://example.org", "/work/repo", domain.OwnerScopeUser)
			if err != nil || !connectcommand.VerifyExact(first, "https://example.org", posix, false) {
				t.Fatalf("invalid POSIX command: %q err=%v", posix, err)
			}
			win, err := powerShellCommand(first, "https://example.org", "/work/repo", domain.OwnerScopeTenant)
			if err != nil || !connectcommand.VerifyExact(first, "https://example.org", win, true) {
				t.Fatalf("invalid PowerShell command: %q err=%v", win, err)
			}
		})
	}
}

func TestDefaultReleaseResolverNoFallbackOnInvalidLatest(t *testing.T) {
	t.Parallel()
	posixSHA := strings.Repeat("a", 64)
	winSHA := strings.Repeat("b", 64)
	mismatched := newTestManifestJSON(t, clientdist.ChannelStable, "2.3.4-SNAPSHOT.1", "0", posixSHA, winSHA)
	for _, tc := range []struct {
		name   string
		status int
		body   []byte
	}{
		{name: "http_error", status: http.StatusInternalServerError},
		{name: "channel_version_mismatch", status: http.StatusOK, body: mismatched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseURL, hits := startTestLatestServer(t, tc.status, tc.body)
			svc := New(Dependencies{
				Base:                  shared.New(shared.Deps{}),
				Environment:           iampub.EnvTest,
				ClientDownloadBaseURL: baseURL,
			})
			if _, err := svc.resolveInstallTarget(t.Context()); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if hits.Load() != 1 {
				t.Fatalf("expected single request without fallback, got %d", hits.Load())
			}
		})
	}
}

func TestTeamSetupCommandsAssertTokenScope(t *testing.T) {
	t.Parallel()
	const host = "https://example.org"
	target := testInstallTarget()
	posix, err := FormatOneLineConnectCommand(target, host, "", domain.OwnerScopeTenant)
	if err != nil {
		t.Fatalf("FormatOneLineConnectCommand: %v", err)
	}
	windows, err := powerShellCommand(target, host, "", domain.OwnerScopeTenant)
	if err != nil {
		t.Fatalf("powerShellCommand: %v", err)
	}
	if !strings.HasSuffix(posix, " --scope tenant)") || !strings.Contains(windows, " -Scope 'tenant' } finally") {
		t.Fatalf("team scope was lost during command generation: posix=%q windows=%q", posix, windows)
	}
}
