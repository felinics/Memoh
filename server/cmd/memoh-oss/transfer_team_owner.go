package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"strings"
	"syscall"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const transferTeamOwnerSubcommand = "transfer-team-owner"

type teamOwnerTransferFunc func(ctx context.Context, cfg bootstrap.AllInOneConfig, teamRef, email string, logger *slog.Logger) (iampub.TeamOwnershipTransferResult, error)

func runTransferTeamOwnerCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runTransferTeamOwnerWithRunner(ctx, args, stdout, stderr, transferTeamOwnerWithDB)
}

func runTransferTeamOwnerWithRunner(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	transferFn teamOwnerTransferFunc,
) int {
	fs := flag.NewFlagSet(transferTeamOwnerSubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	teamRef := fs.String("team", "", "target team ID or slug (optional in single_tenant mode)")
	email := fs.String("email", "", "email address of the existing active team member becoming OWNER")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "transfer-team-owner: unexpected positional arguments")
		return 2
	}
	trimmedEmail := strings.TrimSpace(*email)
	if trimmedEmail == "" {
		_, _ = fmt.Fprintln(stderr, "transfer-team-owner: -email is required")
		return 2
	}
	trimmedTeam := strings.TrimSpace(*teamRef)

	cfg, err := loadOSSConfig(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "transfer-team-owner: load config: %v\n", err)
		return 1
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := telemetry.NewLogger(stderr, slog.LevelWarn)
	out, err := transferFn(sigCtx, cfg, trimmedTeam, trimmedEmail, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "transfer-team-owner: %v\n", err)
		return 1
	}
	if out.PreviousOwnerUserID.IsZero() {
		_, _ = fmt.Fprintf(stdout,
			"Team ownership transfer succeeded for team %s: assigned OWNER to %s (no prior owner)\n",
			out.Team.ID.String(), out.NewOwner.UserID.String(),
		)
	} else {
		_, _ = fmt.Fprintf(stdout,
			"Team ownership transfer succeeded for team %s: demoted %s to ADMIN and promoted %s to OWNER\n",
			out.Team.ID.String(), out.PreviousOwnerUserID.String(), out.NewOwner.UserID.String(),
		)
	}
	return 0
}

func transferTeamOwnerWithDB(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	teamRef, email string,
	logger *slog.Logger,
) (iampub.TeamOwnershipTransferResult, error) {
	var out iampub.TeamOwnershipTransferResult
	err := withOperatorIAM(ctx, cfg, logger, func(iamMod *iam.Module) error {
		var transferErr error
		out, transferErr = iamMod.ForceTransferTeamOwnership(ctx, teamRef, email)
		return transferErr
	})
	return out, err
}
