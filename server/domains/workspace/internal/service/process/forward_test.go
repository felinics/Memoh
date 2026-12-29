package process

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

var errStopForwardCheck = errors.New("stop after capturing check context")

type capturingTx struct {
	calls       int
	deadline    time.Time
	hasDeadline bool
	err         error
}

type staticTerminals struct {
	TerminalStore
	rec TerminalRecord
}

type confirmTerminals struct {
	TerminalStore
	renewCalls int
	renewed    []domain.ExecutionID
	renewErr   error
	got        TerminalRecord
	found      bool
	getErr     error
}

func (c *capturingTx) WithinTenantTx(ctx context.Context, _ uuid.UUID, _ *db.TxOptions, _ func(context.Context, db.Tx) error) error {
	c.calls++
	c.deadline, c.hasDeadline = ctx.Deadline()
	c.err = ctx.Err()
	return errStopForwardCheck
}

func (c *capturingTx) WithinTenantRead(context.Context, uuid.UUID, func(context.Context, db.Reader) error) error {
	return errStopForwardCheck
}

func (s staticTerminals) Enabled() bool { return true }
func (s staticTerminals) Get(_ context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (TerminalRecord, bool, error) {
	if s.rec.TenantID == tenant && s.rec.WorkspaceID == ws && s.rec.ID == id {
		return s.rec, true, nil
	}
	return TerminalRecord{}, false, nil
}

func TestForwardUsesInjectedClockAndCallerDeadline(t *testing.T) {
	t.Parallel()
	newFixture := func(reply time.Duration, now func() time.Time) (*Service, *capturingTx, TerminalRecord, shared.Route, shared.SpawnCommand) {
		tx := &capturingTx{}
		base := shared.New(shared.Deps{
			TenantTx: tx,
			Store:    &store.Store{},
			Flags: flags.NewStore(nil, []flags.ReleaseRule{
				{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints},
			}),
			Now: now,
		})
		initiator := uuid.NewV7()
		original := TerminalRecord{
			State:    TerminalDispatched,
			TenantID: uuid.NewV7(), ID: domain.NewExecutionID(), WorkspaceID: public.NewWorkspaceID(),
			Initiator: initiator, CredentialID: domain.NewCredentialID(), BootSequence: 2, SpawnMayHaveBeenSent: true,
		}
		route := shared.Route{Credential: original.CredentialID, Start: original.BootSequence, Epoch: 3, Holder: uuid.NewV4()}
		command := shared.SpawnCommand{Script: "echo hi", Scope: domain.Caller{MemberID: initiator, Session: true}}
		return New(Dependencies{Base: base, Terminals: staticTerminals{rec: original}, Timing: Timing{Reply: reply}}), tx, original, route, command
	}
	fixedNow := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

	t.Run("fixed clock uses timing reply without expiring check context", func(t *testing.T) {
		t.Parallel()
		svc, tx, original, route, command := newFixture(7*time.Second, func() time.Time { return fixedNow })
		var gotJob shared.ForwardedSpawn
		var sendRemaining time.Duration
		_, err := svc.forward(t.Context(), original, route, command, nil, func(ctx context.Context, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
			gotJob = job
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("missing send deadline")
			}
			sendRemaining = time.Until(deadline)
			return true, nil
		})
		if !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		if want := fixedNow.Add(7 * time.Second).UnixMilli(); gotJob.ExpiresAt != want {
			t.Fatalf("ExpiresAt = %d, want %d", gotJob.ExpiresAt, want)
		}
		if sendRemaining <= 5*time.Second || sendRemaining > 7*time.Second {
			t.Fatalf("send remaining = %v, want (5s, 7s]", sendRemaining)
		}
		if tx.calls != 1 || !tx.hasDeadline || tx.err != nil {
			t.Fatalf("check tx calls=%d hasDeadline=%t err=%v", tx.calls, tx.hasDeadline, tx.err)
		}
		if rem := time.Until(tx.deadline); rem <= 5*time.Second || rem > 7*time.Second {
			t.Fatalf("check remaining = %v, want (5s, 7s]", rem)
		}
	})

	t.Run("shorter caller deadline bounds expiry, send, and check context", func(t *testing.T) {
		t.Parallel()
		svc, tx, original, route, command := newFixture(10*time.Second, func() time.Time { return fixedNow })
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var gotJob shared.ForwardedSpawn
		var sendRemaining time.Duration
		_, err := svc.forward(ctx, original, route, command, nil, func(sendCtx context.Context, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
			gotJob = job
			deadline, ok := sendCtx.Deadline()
			if !ok {
				t.Error("missing send deadline")
			}
			sendRemaining = time.Until(deadline)
			return true, nil
		})
		if !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		if gotWindow := time.UnixMilli(gotJob.ExpiresAt).Sub(fixedNow); gotWindow <= 1500*time.Millisecond || gotWindow > 2*time.Second {
			t.Fatalf("expiry window = %v, want (1.5s, 2s]", gotWindow)
		}
		if sendRemaining <= 1500*time.Millisecond || sendRemaining > 2*time.Second {
			t.Fatalf("send remaining = %v, want (1.5s, 2s]", sendRemaining)
		}
		if tx.calls != 1 || !tx.hasDeadline || tx.err != nil {
			t.Fatalf("check tx calls=%d hasDeadline=%t err=%v", tx.calls, tx.hasDeadline, tx.err)
		}
		if rem := time.Until(tx.deadline); rem <= 1500*time.Millisecond || rem > 2*time.Second {
			t.Fatalf("check remaining = %v, want (1.5s, 2s]", rem)
		}
	})

	t.Run("longer caller deadline is capped by timing reply", func(t *testing.T) {
		t.Parallel()
		svc, tx, original, route, command := newFixture(4*time.Second, func() time.Time { return fixedNow })
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var gotJob shared.ForwardedSpawn
		var sendRemaining time.Duration
		_, err := svc.forward(ctx, original, route, command, nil, func(sendCtx context.Context, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
			gotJob = job
			deadline, ok := sendCtx.Deadline()
			if !ok {
				t.Error("missing send deadline")
			}
			sendRemaining = time.Until(deadline)
			return true, nil
		})
		if !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		if want := fixedNow.Add(4 * time.Second).UnixMilli(); gotJob.ExpiresAt != want {
			t.Fatalf("ExpiresAt = %d, want %d", gotJob.ExpiresAt, want)
		}
		if sendRemaining <= 3*time.Second || sendRemaining > 4*time.Second {
			t.Fatalf("send remaining = %v, want (3s, 4s]", sendRemaining)
		}
		if tx.calls != 1 || !tx.hasDeadline || tx.err != nil {
			t.Fatalf("check tx calls=%d hasDeadline=%t err=%v", tx.calls, tx.hasDeadline, tx.err)
		}
		if rem := time.Until(tx.deadline); rem <= 3*time.Second || rem > 4*time.Second {
			t.Fatalf("check remaining = %v, want (3s, 4s]", rem)
		}
	})

	t.Run("advancing injected clock past expiry expires check context", func(t *testing.T) {
		t.Parallel()
		var clock atomic.Int64
		clock.Store(fixedNow.UnixMilli())
		svc, tx, original, route, command := newFixture(7*time.Second, func() time.Time { return time.UnixMilli(clock.Load()).UTC() })
		_, err := svc.forward(t.Context(), original, route, command, nil, func(_ context.Context, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
			clock.Store(job.ExpiresAt)
			return true, nil
		})
		if !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		if tx.calls != 1 || !errors.Is(tx.err, context.DeadlineExceeded) {
			t.Fatalf("check tx calls=%d err=%v, want deadline exceeded", tx.calls, tx.err)
		}
	})

	t.Run("caller cancellation after claimed start preserves check deadline", func(t *testing.T) {
		t.Parallel()
		svc, tx, original, route, command := newFixture(7*time.Second, func() time.Time { return fixedNow })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := svc.forward(ctx, original, route, command, nil, func(context.Context, public.WorkspaceID, shared.ForwardedSpawn) (bool, error) {
			cancel()
			return true, nil
		})
		if !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
		}
		if tx.calls != 1 || !tx.hasDeadline || tx.err != nil {
			t.Fatalf("check tx calls=%d hasDeadline=%t err=%v", tx.calls, tx.hasDeadline, tx.err)
		}
		if rem := time.Until(tx.deadline); rem <= 5*time.Second || rem > 7*time.Second {
			t.Fatalf("check remaining = %v, want (5s, 7s]", rem)
		}
	})
}

func (s *confirmTerminals) Enabled() bool { return true }

func (s *confirmTerminals) Renew(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID, uint64, uint64, []domain.ExecutionID) ([]domain.ExecutionID, []domain.ExecutionID, error) {
	s.renewCalls++
	return s.renewed, nil, s.renewErr
}

func (s *confirmTerminals) Get(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (TerminalRecord, bool, error) {
	return s.got, s.found, s.getErr
}

func TestConfirmStartedPromotesOnlyDispatchedAndNeverFakesSuccess(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	base := shared.New(shared.Deps{Now: func() time.Time { return now }})
	exec := domain.Execution{
		ID: domain.NewExecutionID(), TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(),
		CreatedAt: now, CredentialID: domain.NewCredentialID(), BootSequence: 3,
		Initiator: uuid.NewV7(), InitiatorType: "customer", SpawnMayHaveBeenSent: true,
	}
	route := shared.Route{Credential: exec.CredentialID, Start: exec.BootSequence, Epoch: 5}
	dispatched := TerminalRecord{State: TerminalDispatched, Execution: exec}

	t.Run("promotes dispatched record via renew", func(t *testing.T) {
		t.Parallel()
		running := dispatched
		running.State = TerminalRunning
		running.StartConfirmed = true
		store := &confirmTerminals{renewed: []domain.ExecutionID{exec.ID}, got: running, found: true}
		svc := New(Dependencies{Base: base, Terminals: store})
		got := svc.ConfirmStarted(t.Context(), dispatched, route)
		if store.renewCalls != 1 || got.State != TerminalRunning || !got.StartConfirmed {
			t.Fatalf("got state=%s confirmed=%t renewCalls=%d, want running/true/1", got.State, got.StartConfirmed, store.renewCalls)
		}
	})

	t.Run("preserves finished record returned after renew", func(t *testing.T) {
		t.Parallel()
		finished := dispatched
		finished.State = TerminalFinished
		finished.Result = &domain.ExecutionResult{Result: domain.ResultExit, FinishedAt: now}
		store := &confirmTerminals{renewed: nil, got: finished, found: true}
		svc := New(Dependencies{Base: base, Terminals: store})
		got := svc.ConfirmStarted(t.Context(), dispatched, route)
		if store.renewCalls != 1 || got.State != TerminalFinished || got.Result == nil {
			t.Fatalf("got state=%s result=%v renewCalls=%d, want finished/non-nil/1", got.State, got.Result, store.renewCalls)
		}
	})

	t.Run("does not fake running on renew error or miss", func(t *testing.T) {
		t.Parallel()
		for name, store := range map[string]*confirmTerminals{
			"error": {renewErr: errors.New("redis unavailable")},
			"miss":  {renewed: nil, found: false},
		} {
			svc := New(Dependencies{Base: base, Terminals: store})
			got := svc.ConfirmStarted(t.Context(), dispatched, route)
			if store.renewCalls != 1 || got.State != TerminalDispatched || got.StartConfirmed {
				t.Fatalf("%s: got state=%s confirmed=%t renewCalls=%d, want dispatched/false/1", name, got.State, got.StartConfirmed, store.renewCalls)
			}
		}
	})

	t.Run("skips non-dispatched or already terminal records", func(t *testing.T) {
		t.Parallel()
		for _, rec := range []TerminalRecord{
			{State: TerminalRegistered, Execution: exec},
			{State: TerminalRunning, Execution: exec, StartConfirmed: true},
			{State: TerminalCanceled, Execution: exec},
			{State: TerminalFinished, Execution: exec},
		} {
			store := &confirmTerminals{}
			svc := New(Dependencies{Base: base, Terminals: store})
			got := svc.ConfirmStarted(t.Context(), rec, route)
			if store.renewCalls != 0 || got.State != rec.State {
				t.Fatalf("state=%s: renewCalls=%d got=%s, want 0 and unchanged", rec.State, store.renewCalls, got.State)
			}
		}
	})
}
