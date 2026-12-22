package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// withOperatorIAM opens the application database pool and a minimal IAM module for operator recovery
// commands. Security alerts and audit events are written to the transactional outbox so the running
// server delivers them exactly like alerts raised by customer-initiated changes.
func withOperatorIAM(ctx context.Context, cfg bootstrap.AllInOneConfig, logger *slog.Logger, fn func(*iam.Module) error) error {
	resolved, err := cfg.ResolveSecurityDefaults()
	if err != nil {
		return err
	}
	appPoolCfg := bootstrap.ApplyDefaultPoolHardening(resolved.DB, resolved.Env, resolved.IAM.Tenancy.Mode)
	pool, err := openNamedPool(ctx, appPoolCfg, "app", logger, nil, nil)
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	defer pool.Close()

	enqueuer, err := jobs.NewEnqueuer(pool)
	if err != nil {
		return fmt.Errorf("open job enqueuer: %w", err)
	}
	iamMod := iam.New(resolved.IAM, iam.Dependencies{
		Pool:          pool,
		Events:        events.NewTxPublisher(enqueuer),
		LocaleMatcher: bootstrap.BuildLocaleMatcher(resolved.I18N),
		Logger:        logger,
	})
	return fn(iamMod)
}
