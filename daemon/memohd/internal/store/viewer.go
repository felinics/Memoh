package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// ViewerHistory belongs to one PTY. It never uses the connection or the
// storage budget of durable results, input or another terminal's viewers.
type ViewerHistory struct{ db *sql.DB }

// ViewerMark preserves ordering, not a lease. An expired viewer can renew
// its last size; an explicitly detached viewer needs a newer update.
type ViewerMark struct {
	Session, Seq int64
	Detached     bool
	Size         proc.Size
}

// OpenViewerHistory uses SQLite's empty filename for a private temporary
// database. It is created only on overflow and discarded on close. Bound
// scratch pages independently for each PTY; exhaustion must fail closed.
func OpenViewerHistory(ctx context.Context) (*ViewerHistory, error) {
	db, err := sql.Open("sqlite", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, `PRAGMA max_page_count=16384;
 CREATE TABLE viewer_marks (
 viewer_id TEXT PRIMARY KEY, session INTEGER NOT NULL, seq INTEGER NOT NULL,
 detached INTEGER NOT NULL, rows INTEGER NOT NULL, cols INTEGER NOT NULL
 ) STRICT, WITHOUT ROWID`); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &ViewerHistory{db: db}, nil
}

func (h *ViewerHistory) Close() error { return h.db.Close() }

func (h *ViewerHistory) Save(ctx context.Context, id string, mark ViewerMark) error {
	_, err := h.db.ExecContext(ctx, `INSERT OR REPLACE INTO viewer_marks
 (viewer_id,session,seq,detached,rows,cols) VALUES(?,?,?,?,?,?)`, id, mark.Session, mark.Seq, mark.Detached, mark.Size.Rows, mark.Size.Cols)
	return err
}

// Lookup returns a zero revision for an identity never spilled.
func (h *ViewerHistory) Lookup(ctx context.Context, id string) (ViewerMark, error) {
	var mark ViewerMark
	err := h.db.QueryRowContext(ctx, `SELECT session,seq,detached,rows,cols FROM viewer_marks WHERE viewer_id=?`, id).Scan(&mark.Session, &mark.Seq, &mark.Detached, &mark.Size.Rows, &mark.Size.Cols)
	if errors.Is(err, sql.ErrNoRows) {
		return ViewerMark{}, nil
	}
	return mark, err
}
