package dbtest_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestFakeSystemReadRunnerBehavior(t *testing.T) {
	t.Parallel()

	var _ db.SystemReadRunner = (*dbtest.FakeSystemReadRunner)(nil)
	var _ db.GlobalReader = dbtest.FakeGlobalExec()
	var _ db.GlobalReader = dbtest.FakeTx()
	var _ db.GlobalReader = dbtest.FakeReader()
	var _ db.GlobalReader = dbtest.FakeScopedReader()
	var _ db.WriteTx = dbtest.FakeTx()
	var _ db.WriteTx = dbtest.FakeGlobalTx()
	_ = dbtest.FakeWriteTx()
	var _ db.ScopedReader = dbtest.FakeTx()
	if dbtest.FakeGlobalReader() == nil || dbtest.FakeSystemReadTx() == nil {
		t.Fatal("expected non-nil fake global readers")
	}
	if _, ok := any(dbtest.FakeGlobalExec()).(db.WriteTx); ok {
		t.Fatal("FakeGlobalExec (non-tx handle) must not satisfy db.WriteTx")
	}

	runner := &dbtest.FakeSystemReadRunner{}
	var called bool
	if err := runner.WithinSystemRead(t.Context(), func(txCtx context.Context, r db.GlobalReader) error {
		called = true
		if r == nil {
			t.Fatal("expected non-nil GlobalReader token")
		}
		if _, ok := r.(db.GlobalExec); ok {
			t.Fatal("fake system read token must not satisfy GlobalExec")
		}
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("fake system read token must not satisfy WriteTx")
		}
		if _, ok := r.(db.Reader); ok {
			t.Fatal("fake system read token must not satisfy team-scoped Reader")
		}
		if _, ok := r.(db.ScopedReader); ok {
			t.Fatal("fake system read token must not satisfy ScopedReader")
		}
		if nestedErr := runner.WithinSystemRead(txCtx, func(context.Context, db.GlobalReader) error {
			return nil
		}); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinSystemRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinSystemRead failed: %v", err)
	}
	if !called || runner.ReadCalls != 1 {
		t.Fatalf("called=%v ReadCalls=%d, want true and 1", called, runner.ReadCalls)
	}

	injected := errors.New("db unavailable")
	runner.InjectError = injected
	if err := runner.WithinSystemRead(t.Context(), func(context.Context, db.GlobalReader) error {
		t.Fatal("callback must not execute when InjectError is set")
		return nil
	}); !errors.Is(err, injected) {
		t.Fatalf("InjectError err = %v, want %v", err, injected)
	}
	if runner.ReadCalls != 2 {
		t.Fatalf("ReadCalls = %d, want 2", runner.ReadCalls)
	}
}

func TestFakeTransactorAndScopeHelpers(t *testing.T) {
	t.Parallel()

	var _ db.Transactor = (*dbtest.FakeTransactor)(nil)
	var _ db.GlobalReadRunner = (*dbtest.FakeGlobalTransactor)(nil)
	var _ db.ActorReadRunner = (*dbtest.FakeActorReadRunner)(nil)

	ft := dbtest.NewFakeTransactor()
	teamID := uuid.NewV7()
	actorID := uuid.NewV7()

	if err := ft.WithinTeamTx(t.Context(), uuid.Nil(), nil, func(context.Context, db.Tx) error { return nil }); !errors.Is(err, db.ErrInvalidTeamID) {
		t.Fatalf("WithinTeamTx(nil) err = %v, want ErrInvalidTeamID", err)
	}
	if err := ft.WithinTeamRead(t.Context(), uuid.Nil(), func(context.Context, db.Reader) error { return nil }); !errors.Is(err, db.ErrInvalidTeamID) {
		t.Fatalf("WithinTeamRead(nil) err = %v, want ErrInvalidTeamID", err)
	}
	if err := ft.WithinActorRead(t.Context(), uuid.Nil(), func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(err, db.ErrInvalidActorID) {
		t.Fatalf("WithinActorRead(nil) err = %v, want ErrInvalidActorID", err)
	}

	if err := ft.WithinTeamTx(t.Context(), teamID, nil, func(txCtx context.Context, tx db.Tx) error {
		if nestedErr := ft.WithinGlobalTx(txCtx, nil, func(context.Context, db.GlobalTx) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinGlobalTx inside WithinTeamTx err = %v, want ErrNestedTx", nestedErr)
		}
		if actorErr := db.WithActorScope(txCtx, tx, actorID, func(context.Context) error { return nil }); actorErr != nil {
			return actorErr
		}
		otherTeam := uuid.NewV7()
		return db.WithTeamReadScope(txCtx, tx, otherTeam, func(context.Context, db.Reader) error {
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinTeamTx failed: %v", err)
	}

	if err := ft.WithinTeamRead(t.Context(), teamID, func(txCtx context.Context, _ db.Reader) error {
		if nestedErr := ft.WithinTeamRead(txCtx, teamID, func(context.Context, db.Reader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinTeamRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTeamRead failed: %v", err)
	}

	if err := ft.WithinGlobalRead(t.Context(), &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(txCtx context.Context, r db.GlobalReader) error {
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("WithinGlobalRead token must not satisfy WriteTx")
		}
		if nestedErr := ft.WithinGlobalRead(txCtx, nil, func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinGlobalRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalRead failed: %v", err)
	}

	if err := ft.WithinActorRead(t.Context(), actorID, func(txCtx context.Context, r db.GlobalReader) error {
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("WithinActorRead token must not satisfy WriteTx")
		}
		if nestedErr := ft.WithinActorRead(txCtx, actorID, func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinActorRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinActorRead failed: %v", err)
	}

	if err := ft.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if nestedErr := ft.WithinTeamTx(txCtx, teamID, nil, func(context.Context, db.Tx) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinTeamTx inside WithinGlobalTx err = %v, want ErrNestedTx", nestedErr)
		}
		if scopeErr := db.WithTeamScope(txCtx, tx, teamID, func(context.Context, db.Tx) error {
			return nil
		}); scopeErr != nil {
			return scopeErr
		}
		return db.WithTeamReadScope(txCtx, tx, teamID, func(context.Context, db.Reader) error {
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx failed: %v", err)
	}

	if len(ft.WriteCalls) != 1 || len(ft.ReadCalls) != 1 || ft.GlobalCalls != 1 || ft.GlobalReadCalls != 1 || len(ft.ActorReadCalls) != 1 {
		t.Fatalf("unexpected FakeTransactor call counts: write=%d read=%d global=%d globalRead=%d actorRead=%d",
			len(ft.WriteCalls), len(ft.ReadCalls), ft.GlobalCalls, ft.GlobalReadCalls, len(ft.ActorReadCalls))
	}

	injected := errors.New("injected failure")
	ft.InjectError = injected
	if err := ft.WithinGlobalTx(t.Context(), nil, func(context.Context, db.GlobalTx) error { return nil }); !errors.Is(err, injected) {
		t.Fatalf("InjectError err = %v, want %v", err, injected)
	}
}

func TestFakeGlobalTransactorAndFakeTransactorOptsAndHooks(t *testing.T) {
	t.Parallel()

	t.Run("FakeGlobalTransactor", func(t *testing.T) {
		t.Parallel()
		f := &dbtest.FakeGlobalTransactor{}
		isoOpts := &db.TxOptions{IsoLevel: db.IsoSerializable, MaxRetries: 4}
		readOpts := &db.TxOptions{IsoLevel: db.IsoRepeatableRead}

		var beforeOpts *db.TxOptions
		var rollbackErrs []error
		f.OnBeforeGlobalTx = func(_ context.Context, opts *db.TxOptions) error {
			beforeOpts = opts
			return nil
		}
		f.OnGlobalRollback = func(_ context.Context, err error) {
			rollbackErrs = append(rollbackErrs, err)
		}

		if err := f.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return nil }); err != nil {
			t.Fatalf("WithinGlobalTx commit failed: %v", err)
		}
		if f.GlobalCalls != 1 || f.Committed != 1 || f.RolledBack != 0 || f.LastGlobalTxOpts != isoOpts || beforeOpts != isoOpts {
			t.Fatalf("unexpected commit state: calls=%d committed=%d rolledBack=%d lastOpts=%v beforeOpts=%v",
				f.GlobalCalls, f.Committed, f.RolledBack, f.LastGlobalTxOpts, beforeOpts)
		}

		cbErr := errors.New("callback failed")
		if err := f.WithinGlobalTx(t.Context(), nil, func(context.Context, db.GlobalTx) error { return cbErr }); !errors.Is(err, cbErr) {
			t.Fatalf("WithinGlobalTx rollback err = %v, want %v", err, cbErr)
		}
		if f.LastGlobalTxOpts != nil || f.Committed != 1 || f.RolledBack != 1 || len(rollbackErrs) != 1 || !errors.Is(rollbackErrs[0], cbErr) {
			t.Fatalf("unexpected callback rollback state: lastOpts=%v committed=%d rolledBack=%d rollbackErrs=%v",
				f.LastGlobalTxOpts, f.Committed, f.RolledBack, rollbackErrs)
		}

		beforeErr := errors.New("preflight rejected")
		f.OnBeforeGlobalTx = func(context.Context, *db.TxOptions) error { return beforeErr }
		cbCalled := false
		if err := f.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error {
			cbCalled = true
			return nil
		}); !errors.Is(err, beforeErr) {
			t.Fatalf("OnBeforeGlobalTx err = %v, want %v", err, beforeErr)
		}
		if cbCalled || f.RolledBack != 2 || len(rollbackErrs) != 2 || !errors.Is(rollbackErrs[1], beforeErr) {
			t.Fatalf("unexpected before-hook abort state: cbCalled=%v rolledBack=%d rollbackErrs=%v", cbCalled, f.RolledBack, rollbackErrs)
		}

		if err := f.WithinGlobalRead(t.Context(), readOpts, func(context.Context, db.GlobalReader) error { return nil }); err != nil {
			t.Fatalf("WithinGlobalRead failed: %v", err)
		}
		if f.GlobalReadCalls != 1 || f.LastGlobalReadOpts != readOpts || f.LastReadOpts != readOpts {
			t.Fatalf("unexpected global read state: calls=%d lastGlobal=%v lastLegacy=%v",
				f.GlobalReadCalls, f.LastGlobalReadOpts, f.LastReadOpts)
		}
	})

	t.Run("FakeTransactor", func(t *testing.T) {
		t.Parallel()
		ft := dbtest.NewFakeTransactor()
		isoOpts := &db.TxOptions{IsoLevel: db.IsoSerializable, MaxRetries: 3}
		readOpts := &db.TxOptions{IsoLevel: db.IsoRepeatableRead}

		var observedRollback error
		ft.OnGlobalRollback = func(_ context.Context, err error) {
			observedRollback = err
		}

		if err := ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return nil }); err != nil {
			t.Fatalf("WithinGlobalTx failed: %v", err)
		}
		if ft.Committed != 1 || ft.RolledBack != 0 || ft.LastGlobalTxOpts != isoOpts {
			t.Fatalf("unexpected FakeTransactor commit state: committed=%d rolledBack=%d opts=%v",
				ft.Committed, ft.RolledBack, ft.LastGlobalTxOpts)
		}

		boom := errors.New("write aborted")
		if err := ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("WithinGlobalTx err = %v, want %v", err, boom)
		}
		if ft.RolledBack != 1 || !errors.Is(observedRollback, boom) {
			t.Fatalf("unexpected FakeTransactor rollback state: rolledBack=%d observed=%v", ft.RolledBack, observedRollback)
		}

		if err := ft.WithinGlobalRead(t.Context(), readOpts, func(context.Context, db.GlobalReader) error { return nil }); err != nil {
			t.Fatalf("WithinGlobalRead failed: %v", err)
		}
		if ft.LastGlobalReadOpts != readOpts || ft.LastReadOpts != readOpts {
			t.Fatalf("unexpected FakeTransactor read opts: global=%v legacy=%v", ft.LastGlobalReadOpts, ft.LastReadOpts)
		}

		// Verify concurrent global transactions are race-free.
		var wg sync.WaitGroup
		ft.OnGlobalRollback = nil
		for range 8 {
			wg.Go(func() {
				_ = ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return nil })
			})
		}
		wg.Wait()
		if ft.Committed != 9 {
			t.Fatalf("Committed after concurrent runs = %d, want 9", ft.Committed)
		}
	})
}

func TestStandaloneFakeTeamAndActorRunners(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	actorID := uuid.NewV7()

	tt := &dbtest.FakeTeamTransactor{}
	if err := tt.WithinTeamTx(t.Context(), uuid.Nil(), nil, func(context.Context, db.Tx) error { return nil }); !errors.Is(err, db.ErrInvalidTeamID) {
		t.Fatalf("WithinTeamTx(nil) err = %v, want ErrInvalidTeamID", err)
	}
	opts := &db.TxOptions{IsoLevel: db.IsoReadCommitted}
	if err := tt.WithinTeamTx(t.Context(), teamID, opts, func(context.Context, db.Tx) error { return nil }); err != nil {
		t.Fatalf("WithinTeamTx failed: %v", err)
	}
	if err := tt.WithinTeamRead(t.Context(), teamID, func(context.Context, db.Reader) error { return nil }); err != nil {
		t.Fatalf("WithinTeamRead failed: %v", err)
	}
	if len(tt.WriteCalls) != 1 || tt.WriteCalls[0].TeamID != teamID || tt.WriteCalls[0].Opts != opts || len(tt.ReadCalls) != 1 || tt.ReadCalls[0] != teamID {
		t.Fatalf("unexpected FakeTeamTransactor state: writes=%+v reads=%+v", tt.WriteCalls, tt.ReadCalls)
	}

	ar := &dbtest.FakeActorReadRunner{}
	if err := ar.WithinActorRead(t.Context(), uuid.Nil(), func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(err, db.ErrInvalidActorID) {
		t.Fatalf("WithinActorRead(nil) err = %v, want ErrInvalidActorID", err)
	}
	if err := ar.WithinActorRead(t.Context(), actorID, func(context.Context, db.GlobalReader) error { return nil }); err != nil {
		t.Fatalf("WithinActorRead failed: %v", err)
	}
	if len(ar.ActorCalls) != 1 || ar.ActorCalls[0] != actorID {
		t.Fatalf("unexpected FakeActorReadRunner calls: %+v", ar.ActorCalls)
	}
}
