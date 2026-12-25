package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

func TestResetMFACommandValidationAndSummary(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	t.Setenv("MEMOH_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")

	unexpectedRunner := func(context.Context, bootstrap.AllInOneConfig, string, *slog.Logger) (iampub.MFAResetResult, error) {
		t.Error("runner must not be called for invalid arguments")
		return iampub.MFAResetResult{}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runResetMFAWithRunner(t.Context(), nil, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("missing -email exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "-email is required") {
		t.Fatalf("missing -email stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runResetMFAWithRunner(t.Context(), []string{"-email", "owner@example.com", "extra-arg"}, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("unexpected positional arg exit code = %d, want 2", code)
	}

	setOperatorPoolEnv(t)
	if _, err := loadOSSConfig(""); err != nil {
		t.Fatalf("single-DSN Redis config with agent_worker disabled should validate with max_conns=28, got %v", err)
	}
	const targetEmail = "owner@example.com"
	var gotEmail string
	stdout.Reset()
	stderr.Reset()
	code := runResetMFAWithRunner(
		t.Context(),
		[]string{"-email", " " + targetEmail + " "},
		&stdout,
		&stderr,
		func(_ context.Context, cfg bootstrap.AllInOneConfig, email string, _ *slog.Logger) (iampub.MFAResetResult, error) {
			if cfg.DB.DSN.IsEmpty() {
				t.Error("expected loaded DB DSN in reset-mfa runner")
			}
			if !cfg.Redis.Enabled() || cfg.DB.MaxConns != 28 {
				t.Error("operator must receive the original Redis and pool settings")
			}
			gotEmail = email
			return iampub.MFAResetResult{TOTPRemoved: true, PasskeysRemoved: 2, RecoveryCodesRevoked: 7, SessionsRevoked: 3}, nil
		},
	)
	if code != 0 {
		t.Fatalf("valid reset-mfa exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if gotEmail != targetEmail {
		t.Fatalf("runner received email=%q, want %q", gotEmail, targetEmail)
	}
	wantSummary := "MFA reset succeeded: removed 2 passkey(s), the TOTP authenticator, and 7 unused recovery code(s); revoked 3 session(s)\n"
	if stdout.String() != wantSummary {
		t.Fatalf("reset-mfa stdout = %q, want %q", stdout.String(), wantSummary)
	}
	if strings.Contains(stdout.String()+stderr.String(), targetEmail) {
		t.Fatalf("reset-mfa output must not echo the target email: %q", stdout.String()+stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	failCode := runResetMFAWithRunner(
		t.Context(),
		[]string{"-email", targetEmail},
		&stdout,
		&stderr,
		func(context.Context, bootstrap.AllInOneConfig, string, *slog.Logger) (iampub.MFAResetResult, error) {
			return iampub.MFAResetResult{}, errors.New("user not found")
		},
	)
	if failCode != 1 || !strings.Contains(stderr.String(), "user not found") || stdout.Len() != 0 {
		t.Fatalf("unexpected failure handling: code=%d stdout=%q stderr=%q", failCode, stdout.String(), stderr.String())
	}

	t.Setenv("MEMOH_DB__MAX_CONNS", "22")
	stderr.Reset()
	code = runResetMFAWithRunner(t.Context(), []string{"-email", targetEmail}, &stdout, &stderr, unexpectedRunner)
	if code != 1 || !strings.Contains(stderr.String(), "minimum 23") {
		t.Fatalf("expected shared queue capacity check, got code=%d stderr=%q", code, stderr.String())
	}

	// Explicitly opting in to the embedded AgentCore wakeup worker enforces its additional pool headroom.
	t.Setenv("MEMOH_DB__MAX_CONNS", "28")
	t.Setenv("MEMOH_AGENT_WORKER__ENABLED", "true")
	if _, err := loadOSSConfig(""); err == nil || !strings.Contains(err.Error(), "minimum 32") {
		t.Fatalf("enabling agent_worker on single-DSN pool should require minimum 32 conns, got %v", err)
	}
}
