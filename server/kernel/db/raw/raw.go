// Package raw holds sealed opaque transaction tokens unwrapped exclusively by store/, jobs/, and events/.
package raw

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DBTX matches pgx.Tx, *pgxpool.Pool, and sqlcgen's generated DBTX interface.
type DBTX interface {
	// Exec executes a SQL statement without returning rows.
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	// Query executes a SQL query returning multiple rows.
	Query(context.Context, string, ...any) (pgx.Rows, error)
	// QueryRow executes a SQL query expected to return at most one row.
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Tx is an opaque read-write tenant-scoped transaction token (with SET LOCAL app.tenant_id).
type Tx struct {
	tx    pgx.Tx
	scope any
	fake  bool
}

type readTx struct {
	dbtx DBTX
	fake bool
}

// GlobalTx is an opaque read-write transaction token for non-RLS global tables.
type GlobalTx struct {
	tx    pgx.Tx
	scope any
	fake  bool
}

type globalReadTx struct {
	dbtx DBTX
	fake bool
}

type systemReadTx struct {
	dbtx DBTX
	fake bool
}

// GlobalHandle wraps a pool or DBTX for non-RLS global tables.
type GlobalHandle struct {
	dbtx DBTX
	fake bool
}

// GlobalReader is satisfied by *Pool, GlobalHandle, GlobalTx, Tx, and read-only tenant/global/system transaction tokens.
type GlobalReader interface {
	globalReaderSeal()
	unwrapDBTX() DBTX
}

// Reader is satisfied ONLY by tenant-scoped Tx and read-only tenant tokens (all guarantee SET LOCAL app.tenant_id).
type Reader interface {
	GlobalReader
	tenantReaderSeal()
}

// GlobalExec is satisfied by *Pool, GlobalHandle, GlobalTx, and Tx for auto-commit-safe non-RLS writes.
type GlobalExec interface {
	GlobalReader
	globalExecSeal()
}

// WriteTx is satisfied ONLY by active read-write transactions (Tx and GlobalTx), excluding bare *Pool / GlobalHandle.
// Use WriteTx for row/advisory locks (FOR UPDATE, pg_advisory_xact_lock), multi-statement atomic mutations, and jobs.Enqueuer.
type WriteTx interface {
	GlobalExec
	writeTxSeal()
	unwrapWriteTx() pgx.Tx
	unwrapWriteTxOrFake() (pgx.Tx, bool)
}

// ScopedReader is satisfied ONLY by Tx and GlobalTx, exposing read-only global query access and
// internal transaction-local GUC scope switching via db.WithTenantReadScope without write methods.
type ScopedReader interface {
	GlobalReader
	scopedReaderSeal()
	unwrapScopedTx() (pgx.Tx, any, bool)
}

// NewTx wraps a real pgx.Tx into a sealed tenant-scoped read-write Tx token.
func NewTx(tx pgx.Tx) Tx { return Tx{tx: tx} }

// NewTxWithScope wraps a real pgx.Tx and originating pool GUC scope metadata into a sealed tenant-scoped Tx token.
func NewTxWithScope(tx pgx.Tx, scope any) Tx { return Tx{tx: tx, scope: scope} }

// NewTenantReader wraps a real read-only DBTX into a sealed tenant-scoped read-only Reader token.
func NewTenantReader(dbtx DBTX) Reader { return readTx{dbtx: dbtx} }

// NewGlobalTx wraps a real pgx.Tx into a sealed non-RLS GlobalTx token.
func NewGlobalTx(tx pgx.Tx) GlobalTx { return GlobalTx{tx: tx} }

// NewGlobalTxWithScope wraps a real pgx.Tx and originating pool GUC scope metadata into a sealed non-RLS GlobalTx token.
func NewGlobalTxWithScope(tx pgx.Tx, scope any) GlobalTx { return GlobalTx{tx: tx, scope: scope} }

// NewGlobalReaderTx wraps a real read-only DBTX into a sealed GlobalReader token.
func NewGlobalReaderTx(dbtx DBTX) GlobalReader { return globalReadTx{dbtx: dbtx} }

// NewSystemReader wraps a real read-only system DBTX into a sealed GlobalReader token.
func NewSystemReader(dbtx DBTX) GlobalReader { return systemReadTx{dbtx: dbtx} }

// NewGlobalHandle wraps a real DBTX into a sealed non-RLS GlobalHandle.
func NewGlobalHandle(dbtx DBTX) GlobalHandle { return GlobalHandle{dbtx: dbtx} }

// NewFakeTx constructs an opaque fake Tx token for in-memory unit tests.
func NewFakeTx() Tx { return Tx{fake: true} }

// NewFakeReader constructs an opaque fake tenant-scoped read-only Reader token for in-memory unit tests.
func NewFakeReader() Reader { return readTx{fake: true} }

// NewFakeGlobalTx constructs an opaque fake GlobalTx token for in-memory unit tests.
func NewFakeGlobalTx() GlobalTx { return GlobalTx{fake: true} }

// NewFakeGlobalReaderTx constructs an opaque fake read-only global transaction token for in-memory unit tests.
func NewFakeGlobalReaderTx() GlobalReader { return globalReadTx{fake: true} }

// NewFakeSystemReader constructs an opaque fake read-only system transaction token for in-memory unit tests.
func NewFakeSystemReader() GlobalReader { return systemReadTx{fake: true} }

// NewFakeGlobalHandle constructs an opaque fake GlobalHandle for in-memory unit tests.
func NewFakeGlobalHandle() GlobalHandle { return GlobalHandle{fake: true} }

// UnwrapTx extracts the underlying pgx.Tx from a sealed Tx token.
func UnwrapTx(tx Tx) pgx.Tx { return unwrapPgxTx(tx.tx, tx.fake, "Tx") }

// UnwrapGlobalTx extracts the underlying pgx.Tx from a sealed GlobalTx token.
func UnwrapGlobalTx(tx GlobalTx) pgx.Tx { return unwrapPgxTx(tx.tx, tx.fake, "GlobalTx") }

// UnwrapWriteTx extracts the underlying pgx.Tx from an active read-write WriteTx token.
func UnwrapWriteTx(tx WriteTx) pgx.Tx {
	if tx == nil {
		panic("db/raw: attempted to unwrap nil WriteTx")
	}
	return tx.unwrapWriteTx()
}

// UnwrapWriteTxOrFake extracts the underlying pgx.Tx from a WriteTx token, reporting fake=true
// for in-memory dbtest tokens so db.WithActorScope can operate offline without touching PostgreSQL.
func UnwrapWriteTxOrFake(tx WriteTx) (pgx.Tx, bool) {
	if tx == nil {
		panic("db/raw: attempted to unwrap nil WriteTx")
	}
	return tx.unwrapWriteTxOrFake()
}

// UnwrapReader extracts the underlying DBTX from a tenant-scoped Reader token.
func UnwrapReader(r Reader) DBTX {
	if r == nil {
		panic("db/raw: attempted to unwrap nil Reader")
	}
	return r.unwrapDBTX()
}

// UnwrapGlobalReader extracts the underlying DBTX from a GlobalReader handle.
func UnwrapGlobalReader(r GlobalReader) DBTX {
	if r == nil {
		panic("db/raw: attempted to unwrap nil GlobalReader")
	}
	return r.unwrapDBTX()
}

// UnwrapActiveGlobalTx extracts the underlying DBTX from an active transactional GlobalReader
// (Tx, GlobalTx, WithinGlobalRead, WithinActorRead, or WithinSystemRead) and panics on bare non-tx pools/handles.
func UnwrapActiveGlobalTx(r GlobalReader) DBTX {
	if r == nil {
		panic("db/raw: attempted to unwrap nil GlobalReader")
	}
	switch r.(type) {
	case Tx, GlobalTx, globalReadTx, systemReadTx, readTx:
		return r.unwrapDBTX()
	default:
		panic("db/raw: attempted to execute transaction-scoped SQL on a non-transactional GlobalReader")
	}
}

// UnwrapGlobalExec extracts the underlying DBTX from a GlobalExec handle.
func UnwrapGlobalExec(g GlobalExec) DBTX {
	if g == nil {
		panic("db/raw: attempted to unwrap nil GlobalExec")
	}
	return g.unwrapDBTX()
}

// UnwrapScopedReaderTx extracts the underlying pgx.Tx and originating pool GUC scope metadata from a
// ScopedReader token, reporting fake=true for in-memory dbtest tokens so db.WithTenantScope and
// db.WithTenantReadScope can operate offline without touching PostgreSQL.
func UnwrapScopedReaderTx(s ScopedReader) (pgx.Tx, any, bool) {
	if s == nil {
		panic("db/raw: attempted to unwrap nil ScopedReader")
	}
	return s.unwrapScopedTx()
}

func (Tx) tenantReaderSeal()  {}
func (Tx) globalReaderSeal()  {}
func (Tx) globalExecSeal()    {}
func (Tx) writeTxSeal()       {}
func (Tx) scopedReaderSeal()  {}
func (t Tx) unwrapDBTX() DBTX { return unwrapPgxTx(t.tx, t.fake, "Tx") }
func (t Tx) unwrapWriteTx() pgx.Tx {
	return unwrapPgxTx(t.tx, t.fake, "Tx")
}

func (t Tx) unwrapWriteTxOrFake() (pgx.Tx, bool) {
	if t.fake {
		return nil, true
	}
	return unwrapPgxTx(t.tx, false, "Tx"), false
}

func (t Tx) unwrapScopedTx() (pgx.Tx, any, bool) {
	if t.fake {
		return nil, t.scope, true
	}
	return unwrapPgxTx(t.tx, false, "Tx"), t.scope, false
}

func (readTx) tenantReaderSeal()  {}
func (readTx) globalReaderSeal()  {}
func (r readTx) unwrapDBTX() DBTX { return unwrapDBTXValue(r.dbtx, r.fake, "Reader") }

func (GlobalTx) globalReaderSeal()  {}
func (GlobalTx) globalExecSeal()    {}
func (GlobalTx) writeTxSeal()       {}
func (GlobalTx) scopedReaderSeal()  {}
func (g GlobalTx) unwrapDBTX() DBTX { return unwrapPgxTx(g.tx, g.fake, "GlobalTx") }
func (g GlobalTx) unwrapWriteTx() pgx.Tx {
	return unwrapPgxTx(g.tx, g.fake, "GlobalTx")
}

func (g GlobalTx) unwrapWriteTxOrFake() (pgx.Tx, bool) {
	if g.fake {
		return nil, true
	}
	return unwrapPgxTx(g.tx, false, "GlobalTx"), false
}

func (g GlobalTx) unwrapScopedTx() (pgx.Tx, any, bool) {
	if g.fake {
		return nil, g.scope, true
	}
	return unwrapPgxTx(g.tx, false, "GlobalTx"), g.scope, false
}

func (globalReadTx) globalReaderSeal()  {}
func (g globalReadTx) unwrapDBTX() DBTX { return unwrapDBTXValue(g.dbtx, g.fake, "GlobalReadTx") }

func (systemReadTx) globalReaderSeal()  {}
func (s systemReadTx) unwrapDBTX() DBTX { return unwrapDBTXValue(s.dbtx, s.fake, "SystemReadTx") }

func (GlobalHandle) globalReaderSeal() {}
func (GlobalHandle) globalExecSeal()   {}
func (h GlobalHandle) unwrapDBTX() DBTX {
	return unwrapDBTXValue(h.dbtx, h.fake, "GlobalHandle")
}

func unwrapDBTXValue(dbtx DBTX, fake bool, kind string) DBTX {
	if fake {
		panic("db/raw: attempted to unwrap fake " + kind + " created by dbtest")
	}
	if dbtx == nil {
		panic("db/raw: attempted to unwrap zero-value " + kind)
	}
	return dbtx
}

func unwrapPgxTx(tx pgx.Tx, fake bool, kind string) pgx.Tx {
	if fake {
		panic("db/raw: attempted to unwrap fake " + kind + " created by dbtest")
	}
	if tx == nil {
		panic("db/raw: attempted to unwrap zero-value " + kind)
	}
	return tx
}
