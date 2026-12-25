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

const transferTenantOwnerSubcommand = "transfer-tenant-owner"

type tenantOwnerTransferFunc func(ctx context.Context, cfg bootstrap.AllInOneConfig, tenantRef, email string, logger *slog.Logger) (iampub.TenantOwnershipTransferResult, error)

func runTransferTenantOwnerCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runTransferTenantOwnerWithRunner(ctx, args, stdout, stderr, transferTenantOwnerWithDB)
}

func runTransferTenantOwnerWithRunner(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	transferFn tenantOwnerTransferFunc,
) int {
	fs := flag.NewFlagSet(transferTenantOwnerSubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	tenantRef := fs.String("tenant", "", "target tenant ID or slug (optional in single_tenant mode)")
	email := fs.String("email", "", "email address of the existing active tenant member becoming OWNER")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "transfer-tenant-owner: unexpected positional arguments")
		return 2
	}
	trimmedEmail := strings.TrimSpace(*email)
	if trimmedEmail == "" {
		_, _ = fmt.Fprintln(stderr, "transfer-tenant-owner: -email is required")
		return 2
	}
	trimmedTenant := strings.TrimSpace(*tenantRef)

	cfg, err := loadOSSConfig(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "transfer-tenant-owner: load config: %v\n", err)
		return 1
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := telemetry.NewLogger(stderr, slog.LevelWarn)
	out, err := transferFn(sigCtx, cfg.AllInOneConfig, trimmedTenant, trimmedEmail, logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "transfer-tenant-owner: %v\n", err)
		return 1
	}
	if out.PreviousOwnerUserID.IsZero() {
		_, _ = fmt.Fprintf(stdout,
			"Tenant ownership transfer succeeded for tenant %s: assigned OWNER to %s (no prior owner)\n",
			out.Tenant.ID.String(), out.NewOwner.UserID.String(),
		)
	} else {
		_, _ = fmt.Fprintf(stdout,
			"Tenant ownership transfer succeeded for tenant %s: demoted %s to ADMIN and promoted %s to OWNER\n",
			out.Tenant.ID.String(), out.PreviousOwnerUserID.String(), out.NewOwner.UserID.String(),
		)
	}
	return 0
}

func transferTenantOwnerWithDB(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	tenantRef, email string,
	logger *slog.Logger,
) (iampub.TenantOwnershipTransferResult, error) {
	var out iampub.TenantOwnershipTransferResult
	err := withOperatorIAM(ctx, cfg, logger, func(iamMod *iam.Module) error {
		var transferErr error
		out, transferErr = iamMod.ForceTransferTenantOwnership(ctx, tenantRef, email)
		return transferErr
	})
	return out, err
}
