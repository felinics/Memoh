package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// LockInstanceBootstrap acquires the transaction-scoped advisory lock serializing single-tenant first-run setup.
func (s *Store) LockInstanceBootstrap(ctx context.Context, tx db.WriteTx) error {
	return storeError(s.q.LockInstanceBootstrap(ctx, raw.UnwrapWriteTx(tx)), "failed to lock instance bootstrap")
}

// GetInstanceState reads the immutable single-tenant bootstrap singleton row, returning (zero, false, nil) when uninitialized.
func (s *Store) GetInstanceState(ctx context.Context, r db.GlobalReader) (InstanceState, bool, error) {
	row, err := s.q.GetInstanceState(ctx, raw.UnwrapGlobalReader(r))
	if errors.Is(err, pgx.ErrNoRows) {
		return InstanceState{}, false, nil
	}
	if err != nil {
		return InstanceState{}, false, storeError(err, "failed to query instance state")
	}
	return InstanceState{
		DefaultTenantID: public.TenantIDFromUUID(row.DefaultTenantID),
		InitializedAt:   row.InitializedAt,
	}, true, nil
}

// InsertInstanceState records the unique default tenant anchor once during single-tenant first-run setup.
func (s *Store) InsertInstanceState(ctx context.Context, tx db.WriteTx, defaultTenantID public.TenantID, initializedAt time.Time) (InstanceState, error) {
	row, err := s.q.InsertInstanceState(ctx, raw.UnwrapWriteTx(tx), sqlcgen.InsertInstanceStateParams{
		DefaultTenantID: defaultTenantID.UUID(),
		InitializedAt:   initializedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return InstanceState{}, apperr.Wrap(err, apperr.KindConflict, public.CodeInitialSetupAlreadyDone, "instance has already been initialized")
		}
		return InstanceState{}, storeError(err, "failed to insert instance state")
	}
	return InstanceState{
		DefaultTenantID: public.TenantIDFromUUID(row.DefaultTenantID),
		InitializedAt:   row.InitializedAt,
	}, nil
}
