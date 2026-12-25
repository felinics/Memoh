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

const resetMFASubcommand = "reset-mfa"

type mfaResetFunc func(ctx context.Context, cfg bootstrap.AllInOneConfig, email string, logger *slog.Logger) (iampub.MFAResetResult, error)

func runResetMFACommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runResetMFAWithRunner(ctx, args, stdout, stderr, resetMFAWithDB)
}

func runResetMFAWithRunner(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	resetFn mfaResetFunc,
) int {
	fs := flag.NewFlagSet(resetMFASubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	email := fs.String("email", "", "target user email address")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "reset-mfa: unexpected positional arguments")
		return 2
	}
	trimmedEmail := strings.TrimSpace(*email)
	if trimmedEmail == "" {
		_, _ = fmt.Fprintln(stderr, "reset-mfa: -email is required")
		return 2
	}

	cfg, err := loadOSSConfig(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reset-mfa: load config: %v\n", err)
		return 1
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := telemetry.NewLogger(stderr, slog.LevelWarn)
	out, err := resetFn(sigCtx, cfg.AllInOneConfig, trimmedEmail, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reset-mfa: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout,
		"MFA reset succeeded: removed %d passkey(s), %s, and %d unused recovery code(s); revoked %d session(s)\n",
		out.PasskeysRemoved, totpResetSummary(out.TOTPRemoved), out.RecoveryCodesRevoked, out.SessionsRevoked,
	)
	return 0
}

func totpResetSummary(removed bool) string {
	if removed {
		return "the TOTP authenticator"
	}
	return "no TOTP authenticator"
}

func resetMFAWithDB(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	email string,
	logger *slog.Logger,
) (iampub.MFAResetResult, error) {
	var out iampub.MFAResetResult
	err := withOperatorIAM(ctx, cfg, logger, func(iamMod *iam.Module) error {
		var resetErr error
		out, resetErr = iamMod.ResetUserMFAByEmail(ctx, email)
		return resetErr
	})
	return out, err
}
