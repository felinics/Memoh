// Package dbtest provides pure in-memory fake transactors and opaque tokens for unit testing domain services.
package dbtest

import (
	"context"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var _ db.GlobalReadPool = (*FakeGlobalReadPool)(nil)

type fakeInTxKey struct{}

// TeamTxCall records each WithinTeamTx invocation for unit test assertions.
type TeamTxCall struct {
	// TeamID is the tenant team ID passed to WithinTeamTx.
	TeamID uuid.UUID
	// Opts is the TxOptions pointer passed to WithinTeamTx.
	Opts *db.TxOptions
}

// FakeTeamTransactor implements db.TeamTransactor without touching PostgreSQL.
type FakeTeamTransactor struct {
	mu sync.Mutex
	// WriteCalls records all WithinTeamTx invocations in call order.
	WriteCalls []TeamTxCall
	// ReadCalls records all WithinTeamRead team IDs in call order.
	ReadCalls []uuid.UUID
	// InjectError causes WithinTeamTx and WithinTeamRead to fail immediately when non-nil.
	InjectError error
}

// FakeGlobalTransactor implements db.GlobalTransactor (including GlobalReadRunner) in memory.
type FakeGlobalTransactor struct {
	mu sync.Mutex
	// GlobalCalls counts WithinGlobalTx invocations.
	GlobalCalls int
	// GlobalReadCalls counts WithinGlobalRead invocations.
	GlobalReadCalls int
	// LastGlobalTxOpts records the most recent TxOptions passed to WithinGlobalTx.
	LastGlobalTxOpts *db.TxOptions
	// LastGlobalReadOpts records the most recent TxOptions passed to WithinGlobalRead.
	LastGlobalReadOpts *db.TxOptions
	// LastReadOpts records the most recent TxOptions passed to WithinGlobalRead (mirrors LastGlobalReadOpts).
	LastReadOpts *db.TxOptions
	// Committed counts WithinGlobalTx invocations that completed without error.
	Committed int
	// RolledBack counts WithinGlobalTx invocations that returned an error.
	RolledBack int
	// InjectError causes WithinGlobalTx and WithinGlobalRead to fail immediately when non-nil.
	InjectError error
	// OnBeforeGlobalTx optionally intercepts WithinGlobalTx before the callback runs.
	OnBeforeGlobalTx func(context.Context, *db.TxOptions) error
	// OnGlobalRollback optionally observes errors returned from a WithinGlobalTx attempt.
	OnGlobalRollback func(context.Context, error)
}

// FakeActorReadRunner implements db.ActorReadRunner in memory.
type FakeActorReadRunner struct {
	mu sync.Mutex
	// ActorCalls records all WithinActorRead actor IDs in call order.
	ActorCalls []uuid.UUID
	// InjectError causes WithinActorRead to fail immediately when non-nil.
	InjectError error
}

// FakeTransactor implements db.Transactor (TeamTransactor, GlobalTransactor, ActorReadRunner, and GlobalReader) in memory.
type FakeTransactor struct {
	raw.GlobalHandle
	mu sync.Mutex
	// WriteCalls records all WithinTeamTx invocations in call order.
	WriteCalls []TeamTxCall
	// ReadCalls records all WithinTeamRead team IDs in call order.
	ReadCalls []uuid.UUID
	// GlobalCalls counts WithinGlobalTx invocations.
	GlobalCalls int
	// GlobalReadCalls counts WithinGlobalRead invocations.
	GlobalReadCalls int
	// LastGlobalTxOpts records the most recent TxOptions passed to WithinGlobalTx.
	LastGlobalTxOpts *db.TxOptions
	// LastGlobalReadOpts records the most recent TxOptions passed to WithinGlobalRead.
	LastGlobalReadOpts *db.TxOptions
	// LastReadOpts records the most recent TxOptions passed to WithinGlobalRead (mirrors LastGlobalReadOpts).
	LastReadOpts *db.TxOptions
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

// FakeSystemReadRunner implements db.SystemReadRunner in memory.
type FakeSystemReadRunner struct {
	mu sync.Mutex
	// ReadCalls counts WithinSystemRead invocations.
	ReadCalls int
	// InjectError causes WithinSystemRead to fail immediately when non-nil.
	InjectError error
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

type fakeTeamState struct {
	mu         *sync.Mutex
	writeCalls *[]TeamTxCall
	readCalls  *[]uuid.UUID
	injectErr  *error
}

type fakeGlobalState struct {
	mu           *sync.Mutex
	calls        *int
	readCalls    *int
	lastTxOpts   **db.TxOptions
	lastReadOpts **db.TxOptions
	legacyRead   **db.TxOptions
	committed    *int
	rolledBack   *int
	injectErr    *error
	onBefore     *func(context.Context, *db.TxOptions) error
	onRollback   *func(context.Context, error)
}

type fakeActorState struct {
	mu         *sync.Mutex
	actorCalls *[]uuid.UUID
	injectErr  *error
}

// NewFakeTransactor constructs a FakeTransactor initialized with a fake GlobalHandle token.
func NewFakeTransactor() *FakeTransactor {
	return &FakeTransactor{GlobalHandle: raw.NewFakeGlobalHandle()}
}

// NewFakeGlobalReadPool constructs a FakeGlobalReadPool initialized with a fake read-only GlobalReader token.
func NewFakeGlobalReadPool() *FakeGlobalReadPool {
	return &FakeGlobalReadPool{GlobalReader: raw.NewFakeSystemReader()}
}

// FakeTx returns an opaque fake team-scoped read-write transaction token for unit tests.
func FakeTx() db.Tx {
	return raw.NewFakeTx()
}

// FakeReader returns an opaque fake team-scoped read-only Reader token for unit tests.
func FakeReader() db.Reader {
	return raw.NewFakeReader()
}

// FakeGlobalTx returns an opaque fake global read-write transaction token for unit tests.
func FakeGlobalTx() db.GlobalTx {
	return raw.NewFakeGlobalTx()
}

// FakeWriteTx returns an opaque fake active read-write WriteTx token for unit tests.
func FakeWriteTx() db.WriteTx {
	return raw.NewFakeGlobalTx()
}

// FakeGlobalExec returns an opaque fake GlobalExec token for unit tests.
func FakeGlobalExec() db.GlobalExec {
	return raw.NewFakeGlobalHandle()
}

// FakeGlobalReader returns an opaque fake read-only GlobalReader token for unit tests.
func FakeGlobalReader() db.GlobalReader {
	return raw.NewFakeSystemReader()
}

// FakeScopedReader returns an opaque fake ScopedReader handle for unit tests.
func FakeScopedReader() db.ScopedReader {
	return raw.NewFakeGlobalTx()
}

// FakeSystemReadTx returns an opaque fake read-only system transaction token as db.GlobalReader for unit tests.
func FakeSystemReadTx() db.GlobalReader {
	return raw.NewFakeSystemReader()
}

// WithinTeamTx executes fn with an in-memory fake team-scoped read-write transaction token.
func (f *FakeTeamTransactor) WithinTeamTx(
	ctx context.Context,
	teamID uuid.UUID,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.Tx) error,
) error {
	return f.teamState().runTx(ctx, teamID, opts, fn)
}

// WithinTeamRead executes fn with an in-memory fake team-scoped read-only Reader token.
func (f *FakeTeamTransactor) WithinTeamRead(
	ctx context.Context,
	teamID uuid.UUID,
	fn func(ctx context.Context, r db.Reader) error,
) error {
	return f.teamState().runRead(ctx, teamID, fn)
}

// WithinGlobalTx executes fn with an in-memory fake global transaction token.
func (f *FakeGlobalTransactor) WithinGlobalTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.GlobalTx) error,
) error {
	return f.globalState().runTx(ctx, opts, fn)
}

// WithinGlobalRead executes fn with an in-memory fake read-only global transaction token.
func (f *FakeGlobalTransactor) WithinGlobalRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	return f.globalState().runRead(ctx, opts, fn)
}

// WithinActorRead executes fn with an in-memory fake actor-scoped read-only transaction token.
func (f *FakeActorReadRunner) WithinActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	return f.actorState().runRead(ctx, actorID, fn)
}

// WithinTeamTx executes fn with an in-memory fake team-scoped read-write transaction token.
func (f *FakeTransactor) WithinTeamTx(
	ctx context.Context,
	teamID uuid.UUID,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.Tx) error,
) error {
	return f.teamState().runTx(ctx, teamID, opts, fn)
}

// WithinTeamRead executes fn with an in-memory fake team-scoped read-only Reader token.
func (f *FakeTransactor) WithinTeamRead(
	ctx context.Context,
	teamID uuid.UUID,
	fn func(ctx context.Context, r db.Reader) error,
) error {
	return f.teamState().runRead(ctx, teamID, fn)
}

// WithinGlobalTx executes fn with an in-memory fake global transaction token.
func (f *FakeTransactor) WithinGlobalTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.GlobalTx) error,
) error {
	return f.globalState().runTx(ctx, opts, fn)
}

// WithinGlobalRead executes fn with an in-memory fake read-only global transaction token.
func (f *FakeTransactor) WithinGlobalRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	return f.globalState().runRead(ctx, opts, fn)
}

// WithinActorRead executes fn with an in-memory fake actor-scoped read-only transaction token.
func (f *FakeTransactor) WithinActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	return f.actorState().runRead(ctx, actorID, fn)
}

// WithinSystemRead executes fn with an in-memory fake read-only system transaction token.
func (f *FakeSystemReadRunner) WithinSystemRead(
	ctx context.Context,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	f.mu.Lock()
	f.ReadCalls++
	injErr := f.InjectError
	f.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeSystemReader())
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
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeSystemReader())
}

func (f *FakeTeamTransactor) teamState() fakeTeamState {
	return fakeTeamState{
		mu:         &f.mu,
		writeCalls: &f.WriteCalls,
		readCalls:  &f.ReadCalls,
		injectErr:  &f.InjectError,
	}
}

func (f *FakeGlobalTransactor) globalState() fakeGlobalState {
	return fakeGlobalState{
		mu:           &f.mu,
		calls:        &f.GlobalCalls,
		readCalls:    &f.GlobalReadCalls,
		lastTxOpts:   &f.LastGlobalTxOpts,
		lastReadOpts: &f.LastGlobalReadOpts,
		legacyRead:   &f.LastReadOpts,
		committed:    &f.Committed,
		rolledBack:   &f.RolledBack,
		injectErr:    &f.InjectError,
		onBefore:     &f.OnBeforeGlobalTx,
		onRollback:   &f.OnGlobalRollback,
	}
}

func (f *FakeActorReadRunner) actorState() fakeActorState {
	return fakeActorState{
		mu:         &f.mu,
		actorCalls: &f.ActorCalls,
		injectErr:  &f.InjectError,
	}
}

func (f *FakeTransactor) teamState() fakeTeamState {
	return fakeTeamState{
		mu:         &f.mu,
		writeCalls: &f.WriteCalls,
		readCalls:  &f.ReadCalls,
		injectErr:  &f.InjectError,
	}
}

func (f *FakeTransactor) globalState() fakeGlobalState {
	return fakeGlobalState{
		mu:           &f.mu,
		calls:        &f.GlobalCalls,
		readCalls:    &f.GlobalReadCalls,
		lastTxOpts:   &f.LastGlobalTxOpts,
		lastReadOpts: &f.LastGlobalReadOpts,
		legacyRead:   &f.LastReadOpts,
		committed:    &f.Committed,
		rolledBack:   &f.RolledBack,
		injectErr:    &f.InjectError,
		onBefore:     &f.OnBeforeGlobalTx,
		onRollback:   &f.OnGlobalRollback,
	}
}

func (f *FakeTransactor) actorState() fakeActorState {
	return fakeActorState{
		mu:         &f.mu,
		actorCalls: &f.ActorReadCalls,
		injectErr:  &f.InjectError,
	}
}

func (s fakeTeamState) runTx(
	ctx context.Context,
	teamID uuid.UUID,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.Tx) error,
) error {
	if teamID == uuid.Nil() {
		return db.ErrInvalidTeamID
	}
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	s.mu.Lock()
	*s.writeCalls = append(*s.writeCalls, TeamTxCall{TeamID: teamID, Opts: opts})
	injErr := *s.injectErr
	s.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeTx())
}

func (s fakeTeamState) runRead(
	ctx context.Context,
	teamID uuid.UUID,
	fn func(ctx context.Context, r db.Reader) error,
) error {
	if teamID == uuid.Nil() {
		return db.ErrInvalidTeamID
	}
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	s.mu.Lock()
	*s.readCalls = append(*s.readCalls, teamID)
	injErr := *s.injectErr
	s.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeReader())
}

func (s fakeGlobalState) runTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, tx db.GlobalTx) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	s.mu.Lock()
	*s.calls++
	*s.lastTxOpts = opts
	injErr := *s.injectErr
	onBefore := *s.onBefore
	onRollback := *s.onRollback
	s.mu.Unlock()

	if injErr != nil {
		return s.finishTx(ctx, injErr, onRollback)
	}
	if onBefore != nil {
		if err := onBefore(ctx, opts); err != nil {
			return s.finishTx(ctx, err, onRollback)
		}
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return s.finishTx(ctx, fn(txCtx, raw.NewFakeGlobalTx()), onRollback)
}

func (s fakeGlobalState) finishTx(ctx context.Context, err error, onRollback func(context.Context, error)) error {
	if err != nil {
		s.mu.Lock()
		*s.rolledBack++
		s.mu.Unlock()
		if onRollback != nil {
			onRollback(ctx, err)
		}
		return err
	}
	s.mu.Lock()
	*s.committed++
	s.mu.Unlock()
	return nil
}

func (s fakeGlobalState) runRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if isInFakeTx(ctx) {
		return db.ErrNestedTx
	}
	s.mu.Lock()
	*s.readCalls++
	*s.lastReadOpts = opts
	*s.legacyRead = opts
	injErr := *s.injectErr
	s.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeGlobalReaderTx())
}

func (s fakeActorState) runRead(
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
	s.mu.Lock()
	*s.actorCalls = append(*s.actorCalls, actorID)
	injErr := *s.injectErr
	s.mu.Unlock()

	if injErr != nil {
		return injErr
	}
	txCtx := context.WithValue(ctx, fakeInTxKey{}, true)
	return fn(txCtx, raw.NewFakeGlobalReaderTx())
}

func isInFakeTx(ctx context.Context) bool {
	v, _ := ctx.Value(fakeInTxKey{}).(bool)
	return v
}
