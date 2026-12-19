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

func TestTransferTeamOwnerCommandValidationAndSummary(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	t.Setenv("MEMOH_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")

	unexpectedRunner := func(context.Context, bootstrap.AllInOneConfig, string, string, *slog.Logger) (iampub.TeamOwnershipTransferResult, error) {
		t.Error("runner must not be called for invalid arguments")
		return iampub.TeamOwnershipTransferResult{}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runTransferTeamOwnerWithRunner(t.Context(), nil, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("missing -email exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "-email is required") {
		t.Fatalf("missing -email stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runTransferTeamOwnerWithRunner(t.Context(), []string{"-email", "admin@example.com", "extra"}, &stdout, &stderr, unexpectedRunner); code != 2 {
		t.Fatalf("unexpected positional arg exit code = %d, want 2", code)
	}

	teamID := iampub.TeamIDFromUUID(uuid.NewV7())
	oldOwnerID := iampub.UserIDFromUUID(uuid.NewV7())
	newOwnerID := iampub.UserIDFromUUID(uuid.NewV7())
	const targetEmail = "admin@example.com"
	var gotTeam, gotEmail string

	stdout.Reset()
	stderr.Reset()
	code := runTransferTeamOwnerWithRunner(
		t.Context(),
		[]string{"-team", " acme ", "-email", " " + targetEmail + " "},
		&stdout,
		&stderr,
		func(_ context.Context, cfg bootstrap.AllInOneConfig, teamRef, email string, _ *slog.Logger) (iampub.TeamOwnershipTransferResult, error) {
			if cfg.DB.DSN.IsEmpty() {
				t.Error("expected loaded DB DSN in transfer-team-owner runner")
			}
			gotTeam, gotEmail = teamRef, email
			return iampub.TeamOwnershipTransferResult{
				Team:                iampub.Team{ID: teamID, Slug: "acme"},
				PreviousOwnerUserID: oldOwnerID,
				NewOwner:            iampub.TeamMember{TeamID: teamID, UserID: newOwnerID, Role: iampub.RoleOwner},
			}, nil
		},
	)
	if code != 0 {
		t.Fatalf("valid transfer-team-owner exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if gotTeam != "acme" || gotEmail != targetEmail {
		t.Fatalf("runner received team=%q email=%q, want (%q, %q)", gotTeam, gotEmail, "acme", targetEmail)
	}
	if !strings.Contains(stdout.String(), teamID.String()) || !strings.Contains(stdout.String(), oldOwnerID.String()) || !strings.Contains(stdout.String(), newOwnerID.String()) {
		t.Fatalf("transfer-team-owner stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), targetEmail) {
		t.Fatalf("transfer-team-owner output must not echo target email: %q", stdout.String()+stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	failCode := runTransferTeamOwnerWithRunner(
		t.Context(),
		[]string{"-email", targetEmail},
		&stdout,
		&stderr,
		func(context.Context, bootstrap.AllInOneConfig, string, string, *slog.Logger) (iampub.TeamOwnershipTransferResult, error) {
			return iampub.TeamOwnershipTransferResult{}, errors.New("member not found")
		},
	)
	if failCode != 1 || !strings.Contains(stderr.String(), "member not found") || stdout.Len() != 0 {
		t.Fatalf("unexpected failure handling: code=%d stdout=%q stderr=%q", failCode, stdout.String(), stderr.String())
	}
}
