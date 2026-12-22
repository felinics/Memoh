package dbtest

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var _ pgx.Tx = stubPgxTx{}

// stubPgxTx is a test-only pgx.Tx stub that handles exclusively kernel/db GUC save/set/restore
// statements (SELECT current_setting(...) and SELECT set_config(...)) and panics loudly on any
// other SQL execution or transaction lifecycle method.
type stubPgxTx struct {
	pgx.Tx
}

type stubGUCRow struct{}

func (stubGUCRow) Scan(dest ...any) error {
	for _, d := range dest {
		ptr, ok := d.(**string)
		if !ok {
			return errors.New("dbtest: unexpected scan target for GUC current_setting")
		}
		*ptr = nil
	}
	return nil
}

func (stubPgxTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if isStubGUCSQL(sql, "SELECT current_setting(") {
		return stubGUCRow{}
	}
	panic("dbtest: attempted to execute SQL on in-memory fake tx: " + sql)
}

func (stubPgxTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if isStubGUCSQL(sql, "SELECT set_config(") {
		return pgconn.CommandTag{}, nil
	}
	panic("dbtest: attempted to execute SQL on in-memory fake tx: " + sql)
}

func (stubPgxTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	panic("dbtest: attempted to execute SQL on in-memory fake tx: " + sql)
}

func (stubPgxTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	panic("dbtest: attempted to call SendBatch on in-memory fake tx")
}

func (stubPgxTx) Commit(context.Context) error {
	panic("dbtest: attempted to call Commit on in-memory fake tx")
}

func (stubPgxTx) Rollback(context.Context) error {
	panic("dbtest: attempted to call Rollback on in-memory fake tx")
}

func isStubGUCSQL(sql, prefix string) bool {
	trimmed := strings.TrimSpace(sql)
	return strings.HasPrefix(trimmed, prefix) &&
		!strings.Contains(trimmed, ";") &&
		!strings.Contains(strings.ToUpper(trimmed), " FROM ")
}
