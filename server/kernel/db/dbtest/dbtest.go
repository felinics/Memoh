// Package dbtest provides pure in-memory fake transactors and opaque tokens for unit testing domain services.
package dbtest

import (
	"context"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var (
	_ db.Transactor     = (*FakeTransactor)(nil)
	_ db.GlobalReadPool = (*FakeGlobalReadPool)(nil)
)

type fakeInTxKey struct{}

// TenantTxCall records each WithinTenantTx invocation for unit test assertions.
type TenantTxCall struct {
	// TenantID is the tenant ID passed to WithinTenantTx.
	TenantID uuid.UUID
	// Opts is the TxOptions pointer passed to WithinTenantTx.
	Opts *db.TxOptions
}

// FakeTransactor implements db.Transactor (TenantTransactor, GlobalTransactor, ActorReadRunner, and GlobalReader) in memory.
type FakeTransactor struct {
	raw.GlobalHandle
	mu sync.Mutex
	// WriteCalls records all WithinTenantTx invocations in call order.
	WriteCalls []TenantTxCall
	// ReadCalls records all WithinTenantRead tenant IDs in call order.
	ReadCalls []uuid.UUID
	// GlobalCalls counts WithinGlobalTx invocations.
	GlobalCalls int
	// GlobalReadCalls counts WithinGlobalRead invocations.
	GlobalReadCalls int
	// LastGlobalTxOpts records the most recent TxOptions passed to WithinGlobalTx.
	LastGlobalTxOpts *db.TxOptions
	// LastGlobalReadOpts records the most recent TxOptions passed to WithinGlobalRead.
	LastGlobalReadOpts *db.TxOptions
	// Committed counts WithinGlobalTx invocations that completed without error.
	Committed int
	// RolledBack counts WithinGlobalTx invocations that returned an error.
	RolledBack int
	// ActorReadCalls records all WithinActorRead actor IDs in call order.
	ActorReadCalls []uuid.UUID
	// InjectError causes Within* calls to fail immediately when non-nil.
	InjectError error
	// OnBeforeGlobalTx optionally intercepts WithinGlobalTx before the callback runs.
	OnBeforeGlobalTx func(context.Context, *db.TxOptions) error
	// OnGlobalRollback optionally observes errors returned from a WithinGlobalTx attempt.
	OnGlobalRollback func(context.Context, error)
}

// FakeGlobalReadPool implements db.GlobalReadPool (both db.GlobalReader and db.GlobalReadRunner) in memory.
type FakeGlobalReadPool struct {
	raw.GlobalReader
	mu sync.Mutex
	// ReadCalls counts WithinGlobalRead invocations.
	ReadCalls int
	// LastReadOpts records the most recent TxOptions passed to WithinGlobalRead.
	LastReadOpts *db.TxOptions
	// InjectError causes WithinGlobalRead to fail immediately when non-nil.
	InjectError error
}

// NewFakeTransactor constructs a FakeTransactor initialized with an in-memory GlobalHandle token.
func NewFakeTransactor() *FakeTransactor {
	return &FakeTransactor{GlobalHandle: raw.NewGlobalHandle(stubPgxTx{})}
}

// NewFakeGlobalReadPool constructs a FakeGlobalReadPool initialized with an in-memory read-only GlobalReader token.
func NewFakeGlobalReadPool() *FakeGlobalReadPool {
	return &FakeGlobalReadPool{GlobalReader: raw.NewSystemReader(stubPgxTx{})}
}

// FakeTx returns an opaque fake tenant-scoped read-write transaction token for unit tests.
func FakeTx() db.Tx {
	return raw.NewTx(stubPgxTx{})
}

// FakeReader returns an opaque fake tenant-scoped read-only Reader token for unit tests.
func FakeReader() db.Reader {
	return raw.NewTenantReader(stubPgxTx{})
}

// FakeGlobalTx returns an opaque fake global read-write transaction token for unit tests.
func FakeGlobalTx() db.GlobalTx {
	return raw.NewGlobalTx(stubPgxTx{})
}

// FakeGlobalExec returns an opaque fake GlobalExec token for unit tests.
func FakeGlobalExec() db.GlobalExec {
	return raw.NewGlobalHandle(stubPgxTx{})
}

// FakeGlobalReader returns an opaque fake read-only GlobalReader token for unit tests.
func FakeGlobalReader() db.GlobalReader {
	return raw.NewSystemReader(stubPgxTx{})
}

// WithinTenantTx executes fn with an in-memory fake tenant-scoped read-write transaction token.
func (f *FakeTransactor) WithinTenantTx(
	ctx context.Context,
	tenantID uuid.UUID,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.Tx) error,
) error {
	if tenantID == uuid.Nil() {
		return db.ErrInvalidTenantID
	}
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.WriteCalls = append(f.WriteCalls, TenantTxCall{TenantID: tenantID, Opts: opts})
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	return fn(context.WithValue(ctx, fakeInTxKey{}, true), FakeTx())
}

// WithinTenantRead executes fn with an in-memory fake tenant-scoped read-only Reader token.
func (f *FakeTransactor) WithinTenantRead(
	ctx context.Context,
	tenantID uuid.UUID,
	fn func(ctx context.Context, r db.Reader) error,
) error {
	if tenantID == uuid.Nil() {
		return db.ErrInvalidTenantID
	}
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.ReadCalls = append(f.ReadCalls, tenantID)
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	return fn(context.WithValue(ctx, fakeInTxKey{}, true), FakeReader())
}

// WithinGlobalTx executes fn with an in-memory fake global transaction token.
func (f *FakeTransactor) WithinGlobalTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.GlobalTx) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.GlobalCalls++
	f.LastGlobalTxOpts = opts
	injErr := f.InjectError
	onBefore := f.OnBeforeGlobalTx
	onRollback := f.OnGlobalRollback
	f.mu.Unlock()

	if injErr != nil {
		return f.finishGlobalTx(ctx, injErr, onRollback)
	}
	if onBefore != nil {
		if err := onBefore(ctx, opts); err != nil {
			return f.finishGlobalTx(ctx, err, onRollback)
		}
	}
	return f.finishGlobalTx(ctx, fn(context.WithValue(ctx, fakeInTxKey{}, true), FakeGlobalTx()), onRollback)
}

// WithinGlobalRead executes fn with an in-memory fake read-only global transaction token.
func (f *FakeTransactor) WithinGlobalRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.GlobalReadCalls++
	f.LastGlobalReadOpts = opts
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	return fn(context.WithValue(ctx, fakeInTxKey{}, true), raw.NewGlobalReaderTx(stubPgxTx{}))
}

// WithinActorRead executes fn with an in-memory fake actor-scoped read-only transaction token.
func (f *FakeTransactor) WithinActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if actorID == uuid.Nil() {
		return db.ErrInvalidActorID
	}
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.ActorReadCalls = append(f.ActorReadCalls, actorID)
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	return fn(context.WithValue(ctx, fakeInTxKey{}, true), raw.NewGlobalReaderTx(stubPgxTx{}))
}

func (f *FakeTransactor) finishGlobalTx(ctx context.Context, err error, onRollback func(context.Context, error)) error {
	if err != nil {
		f.mu.Lock()
		f.RolledBack++
		f.mu.Unlock()
		if onRollback != nil {
			onRollback(ctx, err)
		}
		return err
	}
	f.mu.Lock()
	f.Committed++
	f.mu.Unlock()
	return nil
}

// WithinGlobalRead executes fn with an in-memory fake read-only global transaction token.
func (f *FakeGlobalReadPool) WithinGlobalRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.ReadCalls++
	f.LastReadOpts = opts
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	return fn(context.WithValue(ctx, fakeInTxKey{}, true), raw.NewSystemReader(stubPgxTx{}))
}

func isInFakeTx(ctx context.Context) bool {
	v, _ := ctx.Value(fakeInTxKey{}).(bool)
	return v
}
