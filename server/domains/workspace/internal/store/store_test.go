package store

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestBindingReadRequiresNonzeroParent(t *testing.T) {
	t.Parallel()
	row := sqlcgen.WsWorkspaceCredential{ID: uuid.NewV7()}
	binding, err := toCredential(row)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if !binding.ID.IsZero() {
		t.Fatal("invalid binding leaked through conversion")
	}
	row.NativeSessionID = uuid.NewV7()
	if binding, err = toCredential(row); err != nil || binding.NativeSessionID != row.NativeSessionID {
		t.Fatal("parent not preserved", err)
	}
}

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

func TestRouteSourceMatchesStrictTriple(t *testing.T) {
	t.Parallel()
	cred := domain.NewCredentialID()
	otherCred := domain.NewCredentialID()
	active := RouteSource{CredentialID: cred, StartSequence: 2, Epoch: 5}
	if !active.Matches(cred, 2, 5) {
		t.Fatal("expected exact non-zero triple to match")
	}
	for _, tc := range []struct {
		name   string
		source RouteSource
		cred   domain.CredentialID
		start  uint64
		epoch  uint64
	}{
		{"zero credential in source", RouteSource{StartSequence: 2, Epoch: 5}, domain.CredentialID{}, 2, 5},
		{"zero boot in source", RouteSource{CredentialID: cred, Epoch: 5}, cred, 0, 5},
		{"zero epoch in source", RouteSource{CredentialID: cred, StartSequence: 2}, cred, 2, 0},
		{"different credential", active, otherCred, 2, 5},
		{"stale boot", active, cred, 1, 5},
		{"stale epoch", active, cred, 2, 4},
		{"newer unaccepted epoch", active, cred, 2, 6},
	} {
		if tc.source.Matches(tc.cred, tc.start, tc.epoch) {
			t.Fatalf("%s unexpectedly matched", tc.name)
		}
	}
}
