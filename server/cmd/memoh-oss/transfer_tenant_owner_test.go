package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

func TestTransferTenantOwnerCommandValidationAndSummary(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	t.Setenv("MEMOH_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")

	unexpectedRunner := func(context.Context, bootstrap.AllInOneConfig, string, string, *slog.Logger) (iampub.TenantOwnershipTransferResult, error) {
		t.Error("runner must not be called for invalid arguments")
		return iampub.TenantOwnershipTransferResult{}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runTransferTenantOwnerWithRunner(t.Context(), nil, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("missing -email exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "-email is required") {
		t.Fatalf("missing -email stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runTransferTenantOwnerWithRunner(t.Context(), []string{"-email", "admin@example.com", "extra"}, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("unexpected positional arg exit code = %d, want 2", code)
	}

	setOperatorPoolEnv(t)
	tenantID := iampub.TenantIDFromUUID(uuid.NewV7())
	oldOwnerID := iampub.UserIDFromUUID(uuid.NewV7())
	newOwnerID := iampub.UserIDFromUUID(uuid.NewV7())
	const targetEmail = "admin@example.com"
	var gotTenant, gotEmail string

	stdout.Reset()
	stderr.Reset()
	code := runTransferTenantOwnerWithRunner(
		t.Context(),
		[]string{"-tenant", " acme ", "-email", " " + targetEmail + " "},
		&stdout,
		&stderr,
		func(_ context.Context, cfg bootstrap.AllInOneConfig, tenantRef, email string, _ *slog.Logger) (iampub.TenantOwnershipTransferResult, error) {
			if cfg.DB.DSN.IsEmpty() {
				t.Error("expected loaded DB DSN in transfer-tenant-owner runner")
			}
			gotTenant, gotEmail = tenantRef, email
			return iampub.TenantOwnershipTransferResult{
				Tenant:              iampub.Tenant{ID: tenantID, Slug: "acme"},
				PreviousOwnerUserID: oldOwnerID,
				NewOwner:            iampub.TenantMember{TenantID: tenantID, UserID: newOwnerID, Role: iampub.RoleOwner},
			}, nil
		},
	)
	if code != 0 {
		t.Fatalf("valid transfer-tenant-owner exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if gotTenant != "acme" || gotEmail != targetEmail {
		t.Fatalf("runner received tenant=%q email=%q, want (%q, %q)", gotTenant, gotEmail, "acme", targetEmail)
	}
	if !strings.Contains(stdout.String(), tenantID.String()) || !strings.Contains(stdout.String(), oldOwnerID.String()) || !strings.Contains(stdout.String(), newOwnerID.String()) {
		t.Fatalf("transfer-tenant-owner stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), targetEmail) {
		t.Fatalf("transfer-tenant-owner output must not echo target email: %q", stdout.String()+stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	failCode := runTransferTenantOwnerWithRunner(
		t.Context(),
		[]string{"-email", targetEmail},
		&stdout,
		&stderr,
		func(context.Context, bootstrap.AllInOneConfig, string, string, *slog.Logger) (iampub.TenantOwnershipTransferResult, error) {
			return iampub.TenantOwnershipTransferResult{}, errors.New("member not found")
		},
	)
	if failCode != 1 || !strings.Contains(stderr.String(), "member not found") || stdout.Len() != 0 {
		t.Fatalf("unexpected failure handling: code=%d stdout=%q stderr=%q", failCode, stdout.String(), stderr.String())
	}
}
