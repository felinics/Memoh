package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	readScopedGUCSQL = "SELECT current_setting($1, true)"
	setScopedGUCSQL  = "SELECT set_config($1, $2, true)"
)

// WithScopedGUC temporarily sets a validated transaction-local PostgreSQL GUC matching
// ^app\.[a-z][a-z0-9_]{1,62}$ on an active transaction token (Tx, GlobalTx, Reader, or
// transactional GlobalReader), invokes fn, and always restores the prior value on exit using
// a bounded non-canceled context. Non-aborted restore errors fail closed and wrap ErrScopedGUCRestore.
// Reserved kernel GUCs (app.tenant_id, app.global_tx, app.actor_id) are rejected; use Within*,
// WithTenantScope, WithTenantReadScope, or WithActorScope for those.
func WithScopedGUC(
	ctx context.Context,
	tx GlobalReader,
	name string,
	value string,
	fn func(context.Context) error,
) (retErr error) {
	if err := validateDomainScopedGUC(name); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("db: scoped GUC callback must not be nil")
	}
	dbtx := raw.UnwrapActiveGlobalTx(tx)

	var prev *string
	if err := dbtx.QueryRow(ctx, readScopedGUCSQL, name).Scan(&prev); err != nil {
		return fmt.Errorf("db: read scoped GUC %s: %w", name, err)
	}
	if _, err := dbtx.Exec(ctx, setScopedGUCSQL, name, value); err != nil {
		return fmt.Errorf("db: set scoped GUC %s: %w", name, err)
	}
	defer func() {
		prevVal := ""
		if prev != nil {
			prevVal = *prev
		}
		retErr = restoreScopedGUC(ctx, dbtx, name, prevVal, retErr)
	}()
	return fn(ctx)
}

// ResetScopedGUC clears a validated transaction-local domain app.* GUC to the empty string on an
// active transaction token using a bounded non-canceled context. It is intended for pipelined batch
// fallback paths that cannot wrap the query inside WithScopedGUC. Non-aborted reset failures fail
// closed and wrap ErrScopedGUCRestore (joined with runErr when non-nil).
func ResetScopedGUC(ctx context.Context, tx GlobalReader, name string, runErr error) error {
	if err := validateDomainScopedGUC(name); err != nil {
		if runErr == nil {
			return err
		}
		return errors.Join(runErr, err)
	}
	return restoreScopedGUC(ctx, raw.UnwrapActiveGlobalTx(tx), name, "", runErr)
}

func validateDomainScopedGUC(name string) error {
	if !scopedGUCRegex.MatchString(name) {
		return fmt.Errorf("%w: %q must match ^app\\.[a-z][a-z0-9_]{1,62}$", ErrInvalidScopedGUC, name)
	}
	if isReservedKernelGUC(name) {
		return fmt.Errorf("%w: %q is reserved for kernel transaction scopes", ErrInvalidScopedGUC, name)
	}
	return nil
}

func restoreScopedGUC(ctx context.Context, dbtx raw.DBTX, name, prevVal string, runErr error) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultPoolRollbackTimeout)
	defer cancel()
	if _, err := dbtx.Exec(restoreCtx, setScopedGUCSQL, name, prevVal); err != nil {
		if errors.Is(err, pgx.ErrTxClosed) || (runErr != nil && isTxAbortedError(err)) {
			return runErr
		}
		wrapped := fmt.Errorf("%w (%s): %w", ErrScopedGUCRestore, name, err)
		if runErr == nil {
			return wrapped
		}
		return errors.Join(runErr, wrapped)
	}
	return runErr
}
