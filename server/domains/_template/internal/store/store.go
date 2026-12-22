// Package store is the exclusive persistence boundary for the template domain, unwrapping opaque db tokens via kernel/db/raw.
package store

import (
	"context"
	"errors"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// ListItemsParams carries tenant-scoped persistence parameters for listing items.
// Exported store DTOs use only neutral Go and domain types (never pgx, pgtype, pgconn, db/raw, or sqlcgen types).
type ListItemsParams struct {
	TenantID uuid.UUID
	Limit    int32
}

// Store owns PostgreSQL persistence for the template domain and translates driver errors into safe domain apperr values.
type Store struct{}

// New constructs a Store instance.
func New() *Store {
	return &Store{}
}

// InsertItem demonstrates unwrapping db.Tx; replace with sqlcgen queries when scaffolding a concrete domain.
func (s *Store) InsertItem(_ context.Context, tx db.Tx, item public.Item) (public.Item, error) {
	_ = raw.UnwrapTx(tx)
	return item, nil
}

// CountItems demonstrates unwrapping db.Reader for per-tenant limit checks inside WithinTenantTx.
func (s *Store) CountItems(_ context.Context, r db.Reader, _ uuid.UUID) (int64, error) {
	_ = raw.UnwrapReader(r)
	return 0, nil
}

// ListItems demonstrates unwrapping db.Reader (guaranteed to carry SET LOCAL app.tenant_id).
func (s *Store) ListItems(_ context.Context, r db.Reader, _ ListItemsParams) ([]public.Item, error) {
	_ = raw.UnwrapReader(r)
	return []public.Item{}, nil
}

func translateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return public.ErrNotFound()
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.UniqueViolation {
		return apperr.Wrap(err, apperr.KindConflict, public.CodeConflict, "template item already exists")
	}
	return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to execute template database operation")
}
