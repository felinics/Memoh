package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// OutputFiles identifies the original files created before release. An ACK
// can only schedule files already registered by this daemon for removal.
type OutputFiles struct {
	ID             string
	Stdout, Stderr string
	Stage          string
	AckedAt        int64
}

func (s *Store) RegisterOutput(ctx context.Context, files OutputFiles) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO output_receipts (terminal_id,stdout_key,stderr_key) VALUES(?,?,?)`, files.ID, files.Stdout, files.Stderr)
	return err
}

// AcknowledgeOutput starts the optional local retention period in the same
// transaction that removes the acknowledged event. A missing event cannot
// create or renew a receipt.
func (s *Store) AcknowledgeOutput(ctx context.Context, id string, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var terminalID string
		err := tx.QueryRowContext(ctx, `DELETE FROM events WHERE event_id=? AND NOT EXISTS (
    SELECT 1 FROM quarantined_events WHERE event_id=?) RETURNING terminal_id`, id, id).Scan(&terminalID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE output_receipts SET acked_at=? WHERE terminal_id=?`, now.UnixNano(), terminalID)
		return err
	})
}

// ExpiredOutput pages past failures and leaves unacknowledged files alone.
// Recovery may have moved a completed record to a tombstone.
func (s *Store) ExpiredOutput(ctx context.Context, before time.Time, after OutputFiles) ([]OutputFiles, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.terminal_id,a.stdout_key,a.stderr_key,a.stage,a.acked_at FROM output_receipts a
  WHERE (a.acked_at,a.terminal_id)>(?,?) AND a.acked_at<=?
  AND NOT EXISTS(SELECT 1 FROM events e WHERE e.terminal_id=a.terminal_id)
  AND (EXISTS(SELECT 1 FROM terminals t WHERE t.terminal_id=a.terminal_id AND t.result IS NOT NULL)
    OR EXISTS(SELECT 1 FROM tombstones b WHERE b.terminal_id=a.terminal_id))
  ORDER BY a.acked_at,a.terminal_id LIMIT 128`, after.AckedAt, after.ID, before.UnixNano())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var files []OutputFiles
	for rows.Next() {
		var f OutputFiles
		if err = rows.Scan(&f.ID, &f.Stdout, &f.Stderr, &f.Stage, &f.AckedAt); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// ForgetOutput removes only the receipt of this specific cleanup attempt.
func (s *Store) ForgetOutput(ctx context.Context, f OutputFiles) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM output_receipts WHERE terminal_id=? AND acked_at=?`, f.ID, f.AckedAt)
	return err
}
