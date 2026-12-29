package runner

import (
	"context"
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func queueManaged(t *testing.T, s *workspaceSession, owner string, clock int64, in turncontrol.Input) store.TurnControl {
	t.Helper()
	payload, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	entry := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: clock, Payload: string(payload)}
	if ok, admitErr := s.turns.AdmitControl(t.Context(), s.key, owner, entry); admitErr != nil || !ok {
		t.Fatalf("admit: %t, %v", ok, admitErr)
	}
	return entry
}

// Retain every source key. Neither the history position nor the turn clock
// alone can distinguish the two versions of the session.
func revertManagedHead(t *testing.T, w *turn) domain.Session {
	t.Helper()
	var after domain.Session
	if err := w.pool.WithinTenantTx(t.Context(), w.session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		current, lockErr := w.store.LockTurn(ctx, tx, w.stopParams())
		if lockErr != nil {
			return lockErr
		}
		var revertErr error
		after, revertErr = w.store.RevertTo(ctx, tx, store.RevertToParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			TargetCommitIndex: current.HeadCommitIndex, AllowClosedTurn: !current.TurnOpen,
		})
		return revertErr
	}); err != nil {
		t.Fatal(err)
	}
	if after.TurnClock != w.session.TurnClock || after.RevertClock != w.session.RevertClock+1 {
		t.Fatalf("expected only a revision change: %+v", after.Fence())
	}
	return after
}

func requireManagedConflict(t *testing.T, s *workspaceSession, entry store.TurnControl, before domain.Session) {
	t.Helper()
	page, err := s.turns.Read(t.Context(), s.key, entry.MessageID, "")
	if err != nil || page.StreamID != entry.MessageID || len(page.Frames) != 0 ||
		page.Result == nil || page.Result.Clock != 0 || page.Result.Code != public.CodeClockConflict {
		t.Fatalf("expected an independent revision conflict: %+v, %v", page.Result, err)
	}
	if err = s.pool.WithinTenantRead(t.Context(), s.key.TenantID, func(ctx context.Context, r db.Reader) error {
		after, readErr := s.st.GetSession(ctx, r, s.key.TenantID, s.key.SessionID)
		if readErr != nil {
			return readErr
		}
		if after.Fence() != before.Fence() || after.TurnOpen != before.TurnOpen ||
			after.HeadCommitIndex != before.HeadCommitIndex || after.CommitSeq != before.CommitSeq {
			t.Fatal("stale delivery changed the turn or committed history")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestManagedRevisionBeforeOpeningAndReceiptRecovery(t *testing.T) {
	s := newWorkspaceSession(t)
	owner, _ := s.open(t, nil)
	if err := owner.locked(t.Context(), func(ctx context.Context, tx db.Tx, current domain.Session) error {
		_, appendErr := owner.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	if err := owner.release(t.Context(), store.TurnResult{}); err != nil {
		t.Fatal(err)
	}
	note := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: "saved"}, ManagedRevertClock: new(int64)}
	entry := queueManaged(t, s, "", owner.session.TurnClock, note)
	writer := acquireHandoffTurn(t, s.pool, s.st, s.turns, s.key)
	if ready, err := writer.startExecution(t.Context(), writer.controls()); err != nil || !ready || writer.session.TurnOpen {
		t.Fatalf("sealed progress before Finish: %t, %v", ready, err)
	}
	after := revertManagedHead(t, writer)
	if _, err := s.turns.Relinquish(t.Context(), writer.lease, true); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.WithinTenantRead(t.Context(), s.key.TenantID, func(ctx context.Context, r db.Reader) error {
		_, found, readErr := s.st.FindInput(ctx, r, s.key.TenantID, s.key.SessionID, domain.ProgressSourceID(entry.MessageID))
		if !found || readErr != nil {
			t.Fatalf("lost progress source: %v", readErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reject := func(delivery store.TurnControl) {
		t.Helper()
		next := acquireHandoffTurn(t, s.pool, s.st, s.turns, s.key)
		if ready, err := next.startExecution(t.Context(), next.controls()); err != nil || ready {
			t.Fatalf("stale opening: ready=%t, %v", ready, err)
		}
		requireManagedConflict(t, s, delivery, after)
	}
	reject(entry) // The old source must not become a successful receipt.
	for _, in := range []turncontrol.Input{
		{Text: "next"},
		note,
		{Command: &turncontrol.Command{Kind: turncontrol.CommandResume}},
		{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "new", Resume: new(false)}},
		{Command: &turncontrol.Command{Kind: turncontrol.CommandCompact, Resume: new(false)}},
	} {
		in.ManagedRevertClock = new(int64)
		reject(queueManaged(t, s, "", after.TurnClock, in))
	}
}

func TestManagedRevisionOnActiveTurn(t *testing.T) {
	s := newWorkspaceSession(t)
	w, machine := s.open(t, nil)
	// Revert after the worker observed the delivery, just before its write lock.
	var after domain.Session
	w.pool = &beforeWriteTx{TenantTransactor: s.pool, intercept: func() {
		after = revertManagedHead(t, w)
	}}
	input := turncontrol.Input{Text: "next", Predecessor: w.messageID, ManagedRevertClock: new(int64)}
	entry := queueManaged(t, s, w.messageID, w.session.TurnClock, input)
	if err := w.consume(t.Context(), machine, queuedClient(t, s.turns, w.lease, entry.MessageID), domain.AgentState{}); err != nil {
		t.Fatal(err)
	}
	requireManagedConflict(t, s, entry, after)
	if ok, err := s.turns.Relinquish(t.Context(), w.lease, true); err != nil || !ok {
		t.Fatalf("handoff: %t, %v", ok, err)
	}
	// A successor already owns the current revision. Its own turn fence
	// cannot distinguish an old delivery without the queue's revision.
	next, resumed := s.open(t, nil)
	if next.session.RevertClock != after.RevertClock || next.messageID != w.messageID {
		t.Fatal("successor did not recover the original owner on the new revision")
	}
	next.requestIndex = 2
	for _, in := range []turncontrol.Input{
		input,
		{Command: &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: "old"}, Predecessor: w.messageID},
		{Command: &turncontrol.Command{Kind: turncontrol.CommandResume}},
		{Command: &turncontrol.Command{Kind: turncontrol.CommandCompact, Resume: new(true)}},
		{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "new", Resume: new(false)}},
	} {
		in.ManagedRevertClock = new(int64)
		delivery := queueManaged(t, s, next.messageID, next.session.TurnClock, in)
		if err := next.consume(t.Context(), resumed, queuedClient(t, s.turns, next.lease, delivery.MessageID), domain.AgentState{}); err != nil {
			t.Fatal(err)
		}
		requireManagedConflict(t, s, delivery, next.session)
		if view := next.controls(); view.MessageID != next.messageID || len(view.Pending) != 0 || next.requestIndex != 2 {
			t.Fatal("stale delivery joined the owner, blocked the queue or changed the request index")
		}
	}
}
