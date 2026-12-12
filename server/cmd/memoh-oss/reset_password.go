package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	resetPasswordSubcommand = "reset-password"
	maxResetPasswordBytes   = 4096
)

type passwordResetFunc func(ctx context.Context, cfg bootstrap.AllInOneConfig, email, newPassword string, logger *slog.Logger) error

func runResetPasswordCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runResetPasswordWithRunner(ctx, args, stdin, stdout, stderr, resetPasswordWithDB)
}

func runResetPasswordWithRunner(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	resetFn passwordResetFunc,
) int {
	fs := flag.NewFlagSet(resetPasswordSubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	email := fs.String("email", "", "target user email address")
	passwordStdin := fs.Bool("password-stdin", false, "read new password from stdin without prompting (recommended so passwords never echo on a TTY)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "reset-password: unexpected positional arguments")
		return 2
	}
	trimmedEmail := strings.TrimSpace(*email)
	if trimmedEmail == "" {
		_, _ = fmt.Fprintln(stderr, "reset-password: -email is required")
		return 2
	}

	newPassword, err := readNewPassword(stdin, stderr, *passwordStdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reset-password: %v\n", err)
		return 1
	}

	cfg, err := loadOSSConfig(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reset-password: load config: %v\n", err)
		return 1
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := telemetry.NewLogger(stderr, slog.LevelWarn)
	if err := resetFn(sigCtx, cfg, trimmedEmail, newPassword, logger); err != nil {
		_, _ = fmt.Fprintf(stderr, "reset-password: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "password reset succeeded; all existing sessions have been revoked")
	return 0
}

func readNewPassword(stdin io.Reader, stderr io.Writer, passwordStdin bool) (string, error) {
	if stdin == nil {
		return "", errors.New("stdin is required to supply the new password")
	}
	if !passwordStdin && isTerminalReader(stdin) {
		_, _ = fmt.Fprint(stderr, "Warning: interactive terminal input may echo; prefer piping input with -password-stdin.\nEnter new password: ")
	}
	limited := io.LimitReader(stdin, maxResetPasswordBytes+1)
	reader := bufio.NewReader(limited)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	if len(line) > maxResetPasswordBytes {
		return "", errors.New("password input exceeds maximum length")
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", errors.New("new password from stdin must not be empty")
	}
	return password, nil
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func resetPasswordWithDB(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	email string,
	newPassword string,
	logger *slog.Logger,
) error {
	resolved, err := cfg.ResolveSecurityDefaults()
	if err != nil {
		return err
	}
	pool, err := openNamedPool(ctx, resolved.DB, "app", logger, nil, nil)
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	defer pool.Close()

	iamMod := iam.New(resolved.IAM, iam.Dependencies{
		Pool:          pool,
		LocaleMatcher: bootstrap.BuildLocaleMatcher(resolved.I18N),
		Logger:        logger,
	})

	return iamMod.ResetPasswordByEmail(ctx, email, newPassword)
}
