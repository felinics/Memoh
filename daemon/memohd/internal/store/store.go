// Package store keeps the daemon's local state in SQLite: terminal records,
// tombstones, and final events not yet acknowledged by the server, so that a
// restarted daemon can find processes left behind by its previous run and
// still deliver every result.
//
// The database runs in WAL mode with synchronous=FULL: every write is its
// own transaction, and a write returns only after its commit has been
// flushed to disk.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	// Registers the pure Go "sqlite" database/sql driver.
	_ "modernc.org/sqlite"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// connParams are applied by the driver to every new connection, busy_timeout
// first so that the other statements wait for locks instead of failing.
const connParams = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"

// schema keeps one row per terminal record, one per tombstone, and one per
// final event not yet acknowledged; seq orders the events as they were
// queued. quarantined_events marks the events that are not sent again, and
// directory_identity says what the state directory belongs to.
const schema = `
CREATE TABLE IF NOT EXISTS terminals (
	terminal_id TEXT PRIMARY KEY,
	start_seq   INTEGER NOT NULL,
	pid         INTEGER,
	start_time  INTEGER,
	released    INTEGER NOT NULL DEFAULT 0,
	result      BLOB,
	CHECK ((pid IS NULL) = (start_time IS NULL)),
	CHECK (released = 0 OR pid IS NOT NULL)
) STRICT;
CREATE TABLE IF NOT EXISTS tombstones (
	terminal_id TEXT PRIMARY KEY
) STRICT;
CREATE TABLE IF NOT EXISTS events (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id    TEXT NOT NULL UNIQUE,
	terminal_id TEXT NOT NULL,
	payload     BLOB NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS events_by_terminal ON events(terminal_id);
CREATE TABLE IF NOT EXISTS output_receipts (
 terminal_id TEXT PRIMARY KEY,
 stdout_key TEXT NOT NULL,
 stderr_key TEXT NOT NULL,
 stage TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
 acked_at INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS output_receipts_by_time ON output_receipts(acked_at,terminal_id);
CREATE TABLE IF NOT EXISTS quarantined_events (
	event_id TEXT PRIMARY KEY,
	reason   TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS directory_identity (
	id              INTEGER PRIMARY KEY CHECK (id = 1),
	installation_id TEXT NOT NULL,
	tenant_id       TEXT NOT NULL,
	workspace_id    TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS verified_credential (
	id          INTEGER PRIMARY KEY CHECK (id = 1),
	fingerprint BLOB NOT NULL
) STRICT`

const selectRecord = `SELECT terminal_id, start_seq, pid, start_time, released, result FROM terminals`

var (
	// ErrNotFound reports that no record in the required state exists for a
	// terminal ID.
	ErrNotFound = errors.New("store: terminal record not found")
	// ErrEnded reports that a terminal already has a result.
	ErrEnded = errors.New("store: terminal already ended")
)

// Record is the local record of one terminal.
type Record struct {
	TerminalID string
	StartSeq   int64
	// Identity is nil until the terminal's process has been created and its
	// identity written.
	Identity *proc.Identity
	// Released is set just before the process is released to run the user
	// command.
	Released bool
	// Ended is set once the terminal has a result.
	Ended bool
	// Result is the encoded result of an ended terminal.
	Result []byte
}

// Event is a final event waiting to be acknowledged by the server.
type Event struct {
	EventID    string
	TerminalID string
	// Payload is the encoded event.
	Payload []byte
}

// Store is the SQLite-backed local state of the daemon.
type Store struct {
	db *sql.DB
}

type rowScanner interface {
	Scan(dest ...any) error
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Open opens or creates the store at path. Only the owner can access its
// files, whatever the permissions of the directory: SQLite gives its other
// files the permissions of the database.
func Open(ctx context.Context, path string) (*Store, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the caller chooses the state directory.
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err = errors.Join(file.Chmod(0o600), file.Close()); err != nil {
		return nil, fmt.Errorf("store: restrict %s: %w", path, err)
	}
	// The driver treats the part before "?" as the file name.
	db, err := sql.Open("sqlite", path+"?"+connParams)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	// One connection serializes this process's writes.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return nil, errors.Join(fmt.Errorf("store: create schema in %s: %w", path, err), db.Close())
	}
	return &Store{db: db}, nil
}

// Close closes the store.
func (s *Store) Close() error {
	return s.db.Close()
}

// Insert commits a new record without a process identity.
func (s *Store) Insert(ctx context.Context, terminalID string, startSeq int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO terminals (terminal_id, start_seq) VALUES (?, ?)`, terminalID, startSeq)
	if err != nil {
		return fmt.Errorf("store: insert %s: %w", terminalID, err)
	}
	return nil
}

// SetIdentity commits the process identity of a record that has none yet.
func (s *Store) SetIdentity(ctx context.Context, terminalID string, id proc.Identity) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE terminals SET pid = ?, start_time = ? WHERE terminal_id = ? AND pid IS NULL`,
		id.PID, id.StartTime, terminalID)
	if err != nil {
		return fmt.Errorf("store: set identity of %s: %w", terminalID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set identity of %s: %w", terminalID, err)
	}
	if n != 1 {
		return fmt.Errorf("store: set identity of %s: no record without identity: %w", terminalID, ErrNotFound)
	}
	return nil
}

// MarkReleased commits the release mark of a record that has a process
// identity.
func (s *Store) MarkReleased(ctx context.Context, terminalID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE terminals SET released = 1 WHERE terminal_id = ? AND pid IS NOT NULL`, terminalID)
	if err != nil {
		return fmt.Errorf("store: mark %s released: %w", terminalID, err)
	}
	if err := requireOneRow(res); err != nil {
		return fmt.Errorf("store: mark %s released: no record with identity: %w", terminalID, err)
	}
	return nil
}

// Finish ends a record that has not ended yet: it stores the result and
// queues the final event in one transaction. It returns ErrEnded if the
// record already has a result and ErrNotFound if there is no record.
func (s *Store) Finish(ctx context.Context, terminalID string, result []byte, ev Event) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE terminals SET result = ? WHERE terminal_id = ? AND result IS NULL`, result, terminalID)
		if err != nil {
			return err
		}
		if err := requireOneRow(res); err != nil {
			if _, getErr := getRecord(ctx, tx, terminalID); getErr != nil {
				return getErr
			}
			return ErrEnded
		}
		return insertEvent(ctx, tx, ev)
	})
	if err != nil {
		return fmt.Errorf("store: finish %s: %w", terminalID, err)
	}
	return nil
}

// AddTombstone records that a terminal was killed or reported final, and
// reports whether the tombstone is new. A new tombstone and ev, when not nil,
// are committed in one transaction; an existing tombstone leaves the events
// unchanged.
func (s *Store) AddTombstone(ctx context.Context, terminalID string, ev *Event) (bool, error) {
	var added bool
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO tombstones (terminal_id) VALUES (?) ON CONFLICT DO NOTHING`, terminalID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		added = n == 1
		if !added || ev == nil {
			return nil
		}
		return insertEvent(ctx, tx, *ev)
	})
	if err != nil {
		return false, fmt.Errorf("store: add tombstone of %s: %w", terminalID, err)
	}
	return added, nil
}

// HasTombstone reports whether a terminal has a tombstone.
func (s *Store) HasTombstone(ctx context.Context, terminalID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM tombstones WHERE terminal_id = ?`, terminalID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: read tombstone of %s: %w", terminalID, err)
	}
	return n > 0, nil
}

// EventHeaders reads the pending and quarantined identifiers in one SQLite
// snapshot. No output or event payload is needed for a reconnect.
func (s *Store) EventHeaders(ctx context.Context) ([]Event, []Event, error) {
	var pending, quarantined []Event
	rows, err := s.db.QueryContext(ctx, `WITH held AS MATERIALIZED (
      SELECT terminal_id,min(seq) AS since FROM events JOIN quarantined_events USING(event_id) GROUP BY terminal_id)
    SELECT e.event_id,e.terminal_id,q.event_id IS NOT NULL FROM events e
    LEFT JOIN quarantined_events q USING(event_id) LEFT JOIN held USING(terminal_id)
    WHERE q.event_id IS NOT NULL OR held.since IS NULL OR e.seq < held.since ORDER BY e.seq`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ev Event
		var held bool
		if err = rows.Scan(&ev.EventID, &ev.TerminalID, &held); err != nil {
			return nil, nil, err
		}
		if held {
			quarantined = append(quarantined, ev)
		} else {
			pending = append(pending, ev)
		}
	}
	return pending, quarantined, rows.Err()
}

// PendingEvents returns the final events eligible for delivery in order.
func (s *Store) PendingEvents(ctx context.Context) ([]Event, error) {
	var out []Event
	err := s.VisitPending(ctx, func(ev Event) error { out = append(out, ev); return nil })
	return out, err
}

// VisitPending bounds payload memory and closes every cursor before calling
// visit. A new event wakes the sender for another pass, even during a visit.
func (s *Store) VisitPending(ctx context.Context, visit func(Event) error) error {
	var after, end int64
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM events`).Scan(&end); err != nil {
		return err
	}
	for after < end {
		events, last, err := s.pendingPage(ctx, after, end)
		if err != nil || len(events) == 0 {
			return err
		}
		for _, ev := range events {
			if err = visit(ev); err != nil {
				return err
			}
		}
		after = last
	}
	return nil
}

// Delete removes a record. Removing a missing record is not an error.
func (s *Store) Delete(ctx context.Context, terminalID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM terminals WHERE terminal_id = ?`, terminalID); err != nil {
		return fmt.Errorf("store: delete %s: %w", terminalID, err)
	}
	return nil
}

// Get returns the record for a terminal ID.
func (s *Store) Get(ctx context.Context, terminalID string) (Record, error) {
	rec, err := getRecord(ctx, s.db, terminalID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Record{}, fmt.Errorf("store: get %s: %w", terminalID, err)
	}
	return rec, err
}

// List returns all records ordered by terminal ID.
func (s *Store) List(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, selectRecord+` ORDER BY terminal_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Record
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list: %w", err)
	}
	return out, nil
}

func (s *Store) pendingPage(ctx context.Context, after, end int64) ([]Event, int64, error) {
	// A quarantined event also holds back all later events of its terminal.
	rows, err := s.db.QueryContext(ctx, `WITH held AS MATERIALIZED (
  SELECT terminal_id, min(seq) AS since FROM events JOIN quarantined_events USING (event_id) GROUP BY terminal_id)
  SELECT e.seq,e.event_id,e.terminal_id,e.payload FROM events e LEFT JOIN held USING(terminal_id)
  WHERE e.seq > ? AND e.seq <= ? AND (held.since IS NULL OR e.seq < held.since)
  ORDER BY e.seq LIMIT 128`, after, end)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	var last int64
	for rows.Next() {
		var ev Event
		if err = rows.Scan(&last, &ev.EventID, &ev.TerminalID, &ev.Payload); err != nil {
			return nil, 0, err
		}
		out = append(out, ev)
	}
	return out, last, rows.Err()
}

// inTx runs f in a transaction and commits it if f returns nil.
func (s *Store) inTx(ctx context.Context, f func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

func getRecord(ctx context.Context, q queryRower, terminalID string) (Record, error) {
	rec, err := scanRecord(q.QueryRowContext(ctx, selectRecord+` WHERE terminal_id = ?`, terminalID))
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return rec, err
}

func insertEvent(ctx context.Context, tx *sql.Tx, ev Event) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO events (event_id, terminal_id, payload) VALUES (?, ?, ?)`, ev.EventID, ev.TerminalID, ev.Payload)
	return err
}

// requireOneRow returns ErrNotFound unless res changed exactly one row.
func requireOneRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}

func scanRecord(row rowScanner) (Record, error) {
	var rec Record
	var pid, start sql.NullInt64
	if err := row.Scan(&rec.TerminalID, &rec.StartSeq, &pid, &start, &rec.Released, &rec.Result); err != nil {
		return Record{}, err
	}
	if pid.Valid {
		rec.Identity = &proc.Identity{PID: int(pid.Int64), StartTime: start.Int64}
	}
	rec.Ended = rec.Result != nil
	return rec, nil
}
