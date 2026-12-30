package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// completionFixture writes one session directly through the store.
type completionFixture struct {
	t       *testing.T
	worker  *db.Pool
	st      *store.Store
	session domain.Session
}

func textMessage(text string) domain.UserMessagePayload {
	return domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}}}
}

// newCompletionFixture leaves the first turn open on an unanswered message.
func newCompletionFixture(t *testing.T) *completionFixture {
	t.Helper()
	_, pools, st := openTestEnv(t)
	f := &completionFixture{t: t, worker: pools.Worker, st: st.WithCompletionIntentsEnabled(true)}
	f.session = domain.Session{TenantID: uuid.NewV7(), ID: public.NewSessionID()}
	f.tx(func(ctx context.Context, tx db.Tx) error {
		_, err := f.st.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: f.session.TenantID, ID: f.session.ID})
		return err
	})
	f.begin()
	f.append(false, domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}, textMessage("hi"))
	f.requireIntents()
	return f
}

func (f *completionFixture) tx(fn func(context.Context, db.Tx) error) {
	f.t.Helper()
	if err := f.worker.WithinTenantTx(f.t.Context(), f.session.TenantID, nil, fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *completionFixture) begin() {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx db.Tx) error {
		var err error
		f.session, err = f.st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: f.session.TenantID, SessionID: f.session.ID})
		return err
	})
}

func (f *completionFixture) append(closeTurn bool, payloads ...domain.CommitPayload) int64 {
	f.t.Helper()
	commits := make([]store.CommitInput, len(payloads))
	for i, payload := range payloads {
		commits[i].Payload = payload
	}
	return f.write(f.st, store.AppendCommitGroupParams{CloseTurn: closeTurn, Commits: commits})
}

func (f *completionFixture) write(st *store.Store, params store.AppendCommitGroupParams) int64 {
	f.t.Helper()
	params.TenantID, params.SessionID, params.Fence = f.session.TenantID, f.session.ID, f.session.Fence()
	var index int64
	f.tx(func(ctx context.Context, tx db.Tx) error {
		res, err := st.AppendCommitGroup(ctx, tx, params)
		index = res.CommitIndex
		return err
	})
	return index
}

func (f *completionFixture) stop(st *store.Store) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx db.Tx) error {
		stopped, err := st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: f.session.TenantID, SessionID: f.session.ID, Fence: f.session.Fence()})
		if err == nil && stopped.TurnOpen {
			f.t.Fatalf("turn stayed open: %+v", stopped)
		}
		return err
	})
}

func (f *completionFixture) baseline() store.SessionBaseline {
	f.t.Helper()
	var baseline store.SessionBaseline
	if err := f.worker.WithinTenantRead(f.t.Context(), f.session.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		baseline, err = f.st.GetSessionBaseline(ctx, r, f.session.TenantID, f.session.ID)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return baseline
}

// requireIntents acknowledges every intent, so the next check sees only new ones.
func (f *completionFixture) requireIntents(want ...domain.CompletionOperation) domain.CompletionImmutableResult {
	f.t.Helper()
	got, last := drainCompletionIntents(f.t, f.worker, f.st, f.session.TenantID, f.session.ID)
	if !slices.Equal(got, want) {
		f.t.Fatalf("completion operations = %v, want %v", got, want)
	}
	return last
}

// requireDeferred checks that an open terminal head owes a completion that no reader can materialize early.
func (f *completionFixture) requireDeferred(seq int64) {
	f.t.Helper()
	f.requireIntents()
	err := f.worker.WithinTenantTx(f.t.Context(), f.session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, _, err := f.st.ReconcilePendingCompletionReset(ctx, tx, f.session.TenantID, f.session.ID, time.Time{})
		return err
	})
	if !errors.Is(err, store.ErrProjectionBehind) {
		f.t.Fatalf("reconcile an open turn: %v, want ErrProjectionBehind", err)
	}
	if got := f.baseline(); !got.TurnOpen || got.CompletionSeq != seq || !got.CompletionResetPending {
		f.t.Fatalf("deferred completion = %+v, want an open turn owing a result after sequence %d", got, seq)
	}
}

func TestCompletionPublishesOnClose(t *testing.T) {
	t.Parallel()
	const complete, reset = domain.CompletionOpComplete, domain.CompletionOpReset
	success := domain.CompletedSuccessPayload{}
	requireResult := func(t *testing.T, got domain.CompletionImmutableResult, commit int64, outcome domain.CompletionOutcome) {
		t.Helper()
		if got.CommitIndex != commit || got.Outcome != outcome {
			t.Fatalf("published %+v, want %s at commit %d", got, outcome, commit)
		}
	}

	t.Run("terminal group closes the turn", func(t *testing.T) {
		f := newCompletionFixture(t)
		answer := f.append(true, success)
		requireResult(t, f.requireIntents(complete), answer, domain.CompletionOutcomeSuccess)
	})

	t.Run("first answer closes later", func(t *testing.T) {
		f := newCompletionFixture(t)
		answer := f.append(false, success)
		f.requireDeferred(0)
		f.stop(f.st)
		requireResult(t, f.requireIntents(complete), answer, domain.CompletionOutcomeSuccess)
		if got := f.baseline(); got.TurnOpen || got.CompletionSeq != 1 || got.CompletionResetPending {
			t.Fatalf("closed session = %+v, want sequence 1 owing nothing", got)
		}
	})

	t.Run("later answer closes later", func(t *testing.T) {
		f := newCompletionFixture(t)
		f.append(true, success)
		f.requireIntents(complete)
		f.begin()
		f.append(false, textMessage("again"))
		f.requireIntents(reset)
		answer := f.append(false, success)
		f.requireDeferred(2)
		f.stop(f.st)
		requireResult(t, f.requireIntents(reset, complete), answer, domain.CompletionOutcomeSuccess)
	})

	t.Run("failure closes in the same transaction", func(t *testing.T) {
		f := newCompletionFixture(t)
		var failed int64
		f.tx(func(ctx context.Context, tx db.Tx) error {
			res, err := f.st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: f.session.TenantID, SessionID: f.session.ID, Fence: f.session.Fence(),
				Commits: []store.CommitInput{{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "failed"}}},
			})
			if err != nil {
				return err
			}
			failed = res.CommitIndex
			_, err = f.st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: f.session.TenantID, SessionID: f.session.ID, Fence: f.session.Fence()})
			return err
		})
		requireResult(t, f.requireIntents(complete), failed, domain.CompletionOutcomeFailure)
	})

	t.Run("follow-up supersedes a deferred answer", func(t *testing.T) {
		f := newCompletionFixture(t)
		f.append(false, success)
		f.requireDeferred(0)
		f.append(false, textMessage("follow-up"))
		f.requireIntents()
		if got := f.baseline(); got.CompletionResetPending {
			t.Fatalf("follow-up left the superseded answer pending: %+v", got)
		}
		answer := f.append(true, success)
		requireResult(t, f.requireIntents(complete), answer, domain.CompletionOutcomeSuccess)
	})

	t.Run("revert to an answer in an open turn", func(t *testing.T) {
		f := newCompletionFixture(t)
		answer := f.append(true, success)
		f.requireIntents(complete)
		f.begin()
		f.append(false, textMessage("discarded"))
		f.requireIntents(reset)
		f.tx(func(ctx context.Context, tx db.Tx) error {
			var err error
			f.session, err = f.st.RevertTo(ctx, tx, store.RevertToParams{
				TenantID: f.session.TenantID, SessionID: f.session.ID, Fence: f.session.Fence(), TargetCommitIndex: answer,
			})
			return err
		})
		f.requireDeferred(2)
		f.stop(f.st)
		got := f.requireIntents(reset, complete)
		requireResult(t, got, answer, domain.CompletionOutcomeSuccess)
		if got.RevertClock != f.session.RevertClock {
			t.Fatalf("completion belongs to revision %d, want %d", got.RevertClock, f.session.RevertClock)
		}
	})

	// A writer without an events database can record a completion but not publish
	// it. The first one has no earlier sequence to show that anything is owed.
	const lease = "completion-lease"
	for _, tc := range []struct {
		name                   string
		fenced, answer, closer bool // answer and closer report whether that writer has an events database
	}{
		{name: "events disabled at close", answer: true},
		{name: "events disabled for the first answer and its close"},
		{name: "events enabled for the close", closer: true},
		{name: "fenced answer and close with events disabled", fenced: true},
		{name: "fenced answer with events enabled for the close", fenced: true, closer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompletionFixture(t)
			var statements *explainTracer
			f.worker, statements = traceSessionQueries(t, f.worker)
			params := store.AppendCommitGroupParams{Commits: []store.CommitInput{{Payload: success}}}
			writer := f.st.WithCompletionIntentsEnabled(tc.answer)
			if tc.fenced {
				writer = writer.WithLease(lease)
				f.tx(func(ctx context.Context, tx db.Tx) error {
					var err error
					f.session, err = writer.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: f.session.TenantID, SessionID: f.session.ID})
					return err
				})
				params.ExpectedHeadIndex, params.ExpectedMainTrackIndex, params.ExpectedCommitSeq = &f.session.HeadCommitIndex, &f.session.MainTrackCommitIndex, &f.session.CommitSeq
				clear(statements.calls)
			}
			answer := f.write(writer, params)
			if direct := statements.calls["LockSessionForWrite"] == 0; direct != tc.fenced {
				t.Fatalf("answer took the wrong path: %v", statements.calls)
			}
			f.requireDeferred(0)
			f.stop(f.st.WithCompletionIntentsEnabled(tc.closer))
			if !tc.closer {
				f.requireIntents()
				if got := f.baseline(); got.TurnOpen || got.CompletionSeq != 0 || !got.CompletionResetPending {
					t.Fatalf("disabled close = %+v, want the first completion still owed", got)
				}
			}
			for range 2 {
				f.tx(func(ctx context.Context, tx db.Tx) error {
					seq, _, err := f.st.ReconcilePendingCompletionReset(ctx, tx, f.session.TenantID, f.session.ID, time.Time{})
					if err == nil && seq != 1 {
						t.Fatalf("reconciled to sequence %d, want 1", seq)
					}
					return err
				})
			}
			requireResult(t, f.requireIntents(complete), answer, domain.CompletionOutcomeSuccess)
		})
	}

	t.Run("closing group with events disabled", func(t *testing.T) {
		f := newCompletionFixture(t)
		disabled := f.st.WithCompletionIntentsEnabled(false)
		// Work that has not completed yet owes nothing.
		f.write(disabled, store.AppendCommitGroupParams{Commits: []store.CommitInput{{Payload: textMessage("more")}}})
		if got := f.baseline(); got.CompletionResetPending {
			t.Fatalf("unanswered session owes a completion: %+v", got)
		}
		answer := f.write(disabled, store.AppendCommitGroupParams{CloseTurn: true, Commits: []store.CommitInput{{Payload: success}}})
		if got := f.baseline(); got.TurnOpen || got.CompletionSeq != 0 || !got.CompletionResetPending {
			t.Fatalf("disabled close = %+v, want the first completion owed", got)
		}
		// New input supersedes it, as it would a published completion.
		f.begin()
		f.append(false, textMessage("again"))
		f.requireIntents()
		later := f.append(true, success)
		if got := f.requireIntents(complete); got.CommitIndex != later || later == answer {
			t.Fatalf("published %+v, want the later answer at %d", got, later)
		}
	})
}

func TestExecutionWaitLastFailurePublishesCompletion(t *testing.T) {
	t.Parallel()
	f := newCompletionFixture(t)
	call := orphanCall(time.Now().UTC().Add(time.Hour))
	call.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
	f.append(false, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}})
	baseline := f.baseline()
	f.tx(func(ctx context.Context, tx db.Tx) error {
		locked, err := f.st.LockSessionStateMatchingBaseline(ctx, tx, f.session.TenantID, f.session.ID, baseline)
		if err != nil {
			return err
		}
		recovered, open, err := agentcore.RecoverExecutionWaitTx(ctx, tx, f.st, locked, call)
		if err == nil && (open || !recovered.Owner.IsZero()) {
			t.Fatalf("unprovable wait recovered %+v with the turn open=%t", recovered, open)
		}
		return err
	})
	closed := orphanSnapshot(t.Context(), t, f.worker, store.TurnKey{TenantID: f.session.TenantID, SessionID: f.session.ID})
	if closed.Session.TurnOpen || closed.State.Stage != domain.StateStageCompletedFailure || closed.Session.NextAwaitTimeoutAt != nil {
		t.Fatalf("failed wait left deadline %v on %+v in stage %s", closed.Session.NextAwaitTimeoutAt, closed.Session, closed.State.Stage)
	}
	got := f.requireIntents(domain.CompletionOpComplete)
	if got.CommitIndex != closed.Session.HeadCommitIndex || got.Outcome != domain.CompletionOutcomeFailure {
		t.Fatalf("published %+v, want the failure at head %d", got, closed.Session.HeadCommitIndex)
	}
}
