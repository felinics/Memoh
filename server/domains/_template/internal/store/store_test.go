package store

import (
	"errors"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestTranslateError(t *testing.T) {
	t.Parallel()

	if New() == nil {
		t.Fatal("expected non-nil Store")
	}
	if err := translateError(nil); err != nil {
		t.Fatalf("expected nil for nil error, got %v", err)
	}

	_ = apperrtest.RequireCode(t, translateError(pgx.ErrNoRows), public.CodeNotFound)
	_ = apperrtest.RequireCode(t, translateError(&pgconn.PgError{Code: pgerrcode.UniqueViolation}), public.CodeConflict)
	_ = apperrtest.RequireCode(t, translateError(errors.New("connection reset")), public.CodeStoreFailed)
}
