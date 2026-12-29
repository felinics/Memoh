// Package db provides transaction-pooler-safe pgx/v5 connection pools and compile-time opaque RLS transaction tokens.
package db

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// DefaultMaxRetries is the default retry budget for transient serialization/deadlock errors.
const DefaultMaxRetries = 3

// Supported PostgreSQL transaction isolation levels.
const (
	// IsoDefault uses the PostgreSQL connection's default isolation level.
	IsoDefault IsoLevel = ""
	// IsoReadCommitted uses PostgreSQL READ COMMITTED isolation.
	IsoReadCommitted IsoLevel = "read committed"
	// IsoRepeatableRead uses PostgreSQL REPEATABLE READ isolation.
	IsoRepeatableRead IsoLevel = "repeatable read"
	// IsoSerializable uses PostgreSQL SERIALIZABLE isolation.
	IsoSerializable IsoLevel = "serializable"
)

// Sentinel errors returned by transaction runners when invariants are violated.
var (
	// ErrNestedTx is returned when a Within* runner is called inside an active transaction.
	ErrNestedTx = errors.New("db: nested transaction is not allowed")
	// ErrInvalidTenantID is returned when a tenant-scoped transaction or scope is requested with a nil TenantID.
	ErrInvalidTenantID = errors.New("db: tenant ID must not be nil")
	// ErrInvalidActorID is returned when an actor-scoped read or scope is requested with a nil ActorID.
	ErrInvalidActorID = errors.New("db: actor ID must not be nil")
	// ErrInvalidScopedGUC is returned when a configured ExtraResetGUCs name violates ^app\.[a-z][a-z0-9_]{1,62}$.
	ErrInvalidScopedGUC = errors.New("db: invalid scoped GUC name")
	// ErrSingleQueryReadExceeded is returned when a single-query 1-RTT read attempts more than one SQL statement.
	ErrSingleQueryReadExceeded = errors.New("db: single-query read allows at most one statement")
)

type (
	// Tx is an opaque read-write tenant-scoped FORCE RLS transaction token.
	Tx = raw.Tx
	// GlobalTx is an opaque read-write transaction token for non-RLS global tables.
	GlobalTx = raw.GlobalTx
	// WriteTx is satisfied exclusively by active read-write transactions (Tx and GlobalTx), never bare *Pool.
	WriteTx = raw.WriteTx
	// Reader is satisfied exclusively by tenant-scoped Tx and read-only tenant transaction tokens.
	Reader = raw.Reader
	// GlobalReader is satisfied by *Pool, GlobalHandle, GlobalTx, Tx, and read-only tenant/global/system transaction tokens.
	GlobalReader = raw.GlobalReader
	// GlobalExec is satisfied by *Pool, GlobalHandle, GlobalTx, and Tx for auto-commit-safe non-RLS writes.
	GlobalExec = raw.GlobalExec
	// ScopedReader is satisfied exclusively by Tx and GlobalTx tokens for read-only global queries and
	// temporary read-only tenant scope switching via WithTenantReadScope without exposing write methods.
	ScopedReader = raw.ScopedReader
)

// IsoLevel specifies a PostgreSQL transaction isolation level.
type IsoLevel string

// TxOptions configures transaction isolation, statement timeout, and serialization retry behavior.
type TxOptions struct {
	// IsoLevel overrides the PostgreSQL transaction isolation level.
	IsoLevel IsoLevel
	// MaxRetries overrides the serialization/deadlock retry budget when positive.
	MaxRetries int
	// DisableRetry disables automatic retries on serialization/deadlock errors.
	DisableRetry bool
	// StatementTimeout overrides PostgreSQL statement_timeout transaction-locally via set_config when positive.
	StatementTimeout time.Duration
}

// TenantTransactor is the minimal port domain services depend on for tenant-scoped FORCE RLS operations.
type TenantTransactor interface {
	// WithinTenantTx executes fn inside a read-write tenant-scoped FORCE RLS transaction.
	WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *TxOptions, fn func(ctx context.Context, tx Tx) error) error
	// WithinTenantRead executes fn inside a read-only tenant-scoped FORCE RLS transaction.
	WithinTenantRead(ctx context.Context, tenantID uuid.UUID, fn func(ctx context.Context, r Reader) error) error
}

// GlobalReadRunner executes read-only global transactions with app.global_tx='on' and optional isolation level (e.g. IsoRepeatableRead).
type GlobalReadRunner interface {
	// WithinGlobalRead executes fn inside a READ ONLY transaction with app.tenant_id cleared and app.global_tx='on'.
	WithinGlobalRead(ctx context.Context, opts *TxOptions, fn func(ctx context.Context, r GlobalReader) error) error
}

// GlobalReadPool combines direct single-statement GlobalReader access with snapshot-isolated WithinGlobalRead transactions
// on an isolated read-only pool (such as role_admin_ro).
type GlobalReadPool interface {
	GlobalReader
	GlobalReadRunner
}

// ActorReadRunner executes read-only actor-scoped FORCE RLS transactions with app.actor_id set at entry.
type ActorReadRunner interface {
	// WithinActorRead executes fn inside a READ ONLY transaction with app.actor_id set to actorID.
	WithinActorRead(ctx context.Context, actorID uuid.UUID, fn func(ctx context.Context, r GlobalReader) error) error
}

// GlobalTransactor is the port domain services depend on for multi-statement non-RLS global transactions.
type GlobalTransactor interface {
	GlobalReadRunner
	// WithinGlobalTx executes fn inside a read-write transaction for non-RLS global tables.
	WithinGlobalTx(ctx context.Context, opts *TxOptions, fn func(ctx context.Context, tx GlobalTx) error) error
}

// Transactor combines tenant-scoped transactions, global transactions, actor reads, and non-RLS global reads (implemented by *Pool).
type Transactor interface {
	TenantTransactor
	GlobalTransactor
	ActorReadRunner
	GlobalReader
}

// SystemReadRunner is the port background workers depend on for controlled cross-tenant read-only queries under role_system_ro.
type SystemReadRunner interface {
	// WithinSystemRead executes fn inside a READ ONLY transaction with scope GUCs reset and SET LOCAL ROLE role_system_ro active.
	WithinSystemRead(ctx context.Context, fn func(ctx context.Context, r GlobalReader) error) error
}

// CrossTenantReader provides a uniform callback-based dispatch port for background and cross-tenant reads
// without conflating role_system_ro transactions with direct role_admin_ro single-statement handles.
type CrossTenantReader interface {
	// WithinCrossTenantRead invokes fn with a cross-tenant read-only GlobalReader handle.
	// When backed by SystemReadRunner, fn executes inside a READ ONLY role_system_ro transaction;
	// when backed by DirectCrossTenantReader, fn runs directly on the provided handle with no transaction/snapshot guarantee.
	WithinCrossTenantRead(ctx context.Context, fn func(ctx context.Context, r GlobalReader) error) error
}

type (
	systemCrossTenantReader struct {
		runner SystemReadRunner
	}

	directCrossTenantReader struct {
		reader GlobalReader
	}

	singleTenantReadRunner interface {
		singleTenantRead(ctx context.Context, tenantID uuid.UUID, fn func(ctx context.Context, r Reader) error) error
	}
	tenantActorTxRunner interface {
		withinTenantActorTx(ctx context.Context, tenantID, actorID uuid.UUID, opts *TxOptions, fn func(ctx context.Context, tx Tx) error) error
	}
	tenantActorReadRunner interface {
		withinTenantActorRead(ctx context.Context, tenantID, actorID uuid.UUID, fn func(ctx context.Context, r Reader) error) error
	}
	singleTenantActorReadRunner interface {
		singleTenantActorRead(ctx context.Context, tenantID, actorID uuid.UUID, fn func(ctx context.Context, r Reader) error) error
	}
	tenantReadOptsRunner interface {
		withinTenantReadOpts(ctx context.Context, tenantID uuid.UUID, opts *TxOptions, fn func(ctx context.Context, r Reader) error) error
	}
	tenantReadUnwrapper interface {
		UnwrapTenantRead() TenantTransactor
	}
	singleActorReadRunner interface {
		singleActorRead(ctx context.Context, actorID uuid.UUID, fn func(ctx context.Context, r GlobalReader) error) error
	}
	singleGlobalReadRunner interface {
		singleGlobalRead(ctx context.Context, opts *TxOptions, fn func(ctx context.Context, r GlobalReader) error) error
	}
)

func unwrapTenantRead(tx TenantTransactor) TenantTransactor {
	for {
		u, ok := tx.(tenantReadUnwrapper)
		if !ok {
			return tx
		}
		inner := u.UnwrapTenantRead()
		if inner == nil || inner == tx {
			return tx
		}
		tx = inner
	}
}

// SingleTenantRead executes a single-statement READ ONLY tenant-scoped FORCE RLS query.
// When tx is backed by *Pool, BEGIN READ ONLY, scope set_config, the query, and COMMIT are pipelined
// into a single network round trip; attempting a second SQL statement returns ErrSingleQueryReadExceeded.
func SingleTenantRead(
	ctx context.Context,
	tx TenantTransactor,
	tenantID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	base := unwrapTenantRead(tx)
	if sr, ok := base.(singleTenantReadRunner); ok {
		return sr.singleTenantRead(ctx, tenantID, fn)
	}
	return base.WithinTenantRead(ctx, tenantID, fn)
}

// WithinTenantActorTx executes fn inside a read-write transaction with both app.tenant_id and
// (when actorID is non-nil) app.actor_id set in the initial pipelined setup batch.
func WithinTenantActorTx(
	ctx context.Context,
	tx TenantTransactor,
	tenantID, actorID uuid.UUID,
	opts *TxOptions,
	fn func(ctx context.Context, tx Tx) error,
) error {
	if actorID == uuid.Nil() {
		return tx.WithinTenantTx(ctx, tenantID, opts, fn)
	}
	base := unwrapTenantRead(tx)
	if tr, ok := base.(tenantActorTxRunner); ok {
		return tr.withinTenantActorTx(ctx, tenantID, actorID, opts, fn)
	}
	return base.WithinTenantTx(ctx, tenantID, opts, fn)
}

// WithinTenantActorRead executes fn inside a READ ONLY transaction with both app.tenant_id and
// (when actorID is non-nil) app.actor_id set for FORCE RLS.
func WithinTenantActorRead(
	ctx context.Context,
	tx TenantTransactor,
	tenantID, actorID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	if actorID == uuid.Nil() {
		return tx.WithinTenantRead(ctx, tenantID, fn)
	}
	base := unwrapTenantRead(tx)
	if rr, ok := base.(tenantActorReadRunner); ok {
		return rr.withinTenantActorRead(ctx, tenantID, actorID, fn)
	}
	return base.WithinTenantRead(ctx, tenantID, fn)
}

// SingleTenantActorRead executes a single-statement READ ONLY query with both app.tenant_id and
// (when actorID is non-nil) app.actor_id set in one DB round trip when tx is backed by *Pool.
func SingleTenantActorRead(
	ctx context.Context,
	tx TenantTransactor,
	tenantID, actorID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	if actorID == uuid.Nil() {
		return SingleTenantRead(ctx, tx, tenantID, fn)
	}
	base := unwrapTenantRead(tx)
	if sr, ok := base.(singleTenantActorReadRunner); ok {
		return sr.singleTenantActorRead(ctx, tenantID, actorID, fn)
	}
	return WithinTenantActorRead(ctx, tx, tenantID, actorID, fn)
}

// WithinTenantReadOpts executes fn inside a READ ONLY tenant-scoped FORCE RLS transaction with
// optional isolation level and statement timeout (for example IsoRepeatableRead for multi-query snapshots).
// When tx is backed by *Pool, BEGIN <iso>, READ ONLY and scope set_config are pipelined with the first query.
func WithinTenantReadOpts(
	ctx context.Context,
	tx TenantTransactor,
	tenantID uuid.UUID,
	opts *TxOptions,
	fn func(ctx context.Context, r Reader) error,
) error {
	base := unwrapTenantRead(tx)
	if rr, ok := base.(tenantReadOptsRunner); ok {
		return rr.withinTenantReadOpts(ctx, tenantID, opts, fn)
	}
	return base.WithinTenantRead(ctx, tenantID, fn)
}

// SingleActorRead executes a single-statement READ ONLY actor-scoped FORCE RLS query in one DB round trip
// when runner is backed by *Pool, falling back to WithinActorRead for test fakes.
func SingleActorRead(
	ctx context.Context,
	runner ActorReadRunner,
	actorID uuid.UUID,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	if sr, ok := runner.(singleActorReadRunner); ok {
		return sr.singleActorRead(ctx, actorID, fn)
	}
	return runner.WithinActorRead(ctx, actorID, fn)
}

// SingleGlobalRead executes a single-statement READ ONLY global query in one DB round trip
// when runner is backed by *Pool, falling back to WithinGlobalRead for test fakes.
func SingleGlobalRead(
	ctx context.Context,
	runner GlobalReadRunner,
	opts *TxOptions,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	if sr, ok := runner.(singleGlobalReadRunner); ok {
		return sr.singleGlobalRead(ctx, opts, fn)
	}
	return runner.WithinGlobalRead(ctx, opts, fn)
}

// SystemCrossTenantReader adapts a SystemReadRunner (role_worker -> SET LOCAL ROLE role_system_ro) to CrossTenantReader.
// Returns nil when runner is nil.
func SystemCrossTenantReader(runner SystemReadRunner) CrossTenantReader {
	if runner == nil {
		return nil
	}
	return systemCrossTenantReader{runner: runner}
}

// DirectCrossTenantReader adapts an explicit read-only GlobalReader (such as role_admin_ro) to CrossTenantReader
// without opening an extra transaction or guaranteeing multi-query snapshot isolation.
// Returns nil when reader is nil.
func DirectCrossTenantReader(reader GlobalReader) CrossTenantReader {
	if reader == nil {
		return nil
	}
	return directCrossTenantReader{reader: reader}
}

func (s systemCrossTenantReader) WithinCrossTenantRead(ctx context.Context, fn func(ctx context.Context, r GlobalReader) error) error {
	return s.runner.WithinSystemRead(ctx, fn)
}

func (d directCrossTenantReader) WithinCrossTenantRead(ctx context.Context, fn func(ctx context.Context, r GlobalReader) error) error {
	return fn(ctx, d.reader)
}
