package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestManualCompactionFailureHandoff(t *testing.T) {
	t.Parallel()
	compact := &turncontrol.Command{Kind: turncontrol.CommandCompact, Resume: new(true)}
	cause := errors.New("private dependency detail")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx  context.Context
		err  error
		want string
	}{
		{canceled, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "rejected"), ""},
		{t.Context(), cause, ""},
		{t.Context(), context.Canceled, ""},
		{t.Context(), domain.ErrDispatchCheckFailed, ""},
		{t.Context(), domain.ErrDispatchYielded, ""},
		{t.Context(), store.ErrTurnLeaseLost, ""},
		{t.Context(), apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "rejected"), public.CodeInvalidInput},
		{t.Context(), apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "rejected"), public.CodeInvalidPayload},
		{t.Context(), apperr.New(apperr.KindPrecondition, llm.CodeContextWindowExceeded, "rejected"), llm.CodeContextWindowExceeded},
	} {
		if got := controlErrorCode(tc.ctx, compact, tc.err); got != tc.want {
			t.Errorf("controlErrorCode(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestCreateAskFollowsRevisionNotTurn(t *testing.T) {
	t.Parallel()
	worker := turn{messageID: "owner", session: domain.Session{TurnClock: 5, RevertClock: 2}}
	c := store.TurnControl{MessageID: "ask", ExpectedTurnClock: 3}
	in := turncontrol.Input{Command: &turncontrol.Command{
		Kind: turncontrol.CommandCreateAsk, CreateAsk: &op.CreateAskCommand{ExpectedRevertClock: 2},
	}}
	if worker.staleCommand(c, in) || joinsTurn(*in.Command) {
		t.Fatal("form creation must settle independently across turn changes")
	}
	view := store.TurnSnapshot{Pending: []store.TurnControl{c}}
	if !isClosedStandaloneWrite(false, in, view) || isClosedStandaloneWrite(true, in, view) ||
		isClosedStandaloneWrite(false, in, store.TurnSnapshot{MessageID: worker.messageID}) {
		t.Fatal("only an idle form creation may bypass opening a turn")
	}
	if _, err := worker.inputPosition(t.Context(), nil, in, view, domain.AgentState{}); err != nil {
		t.Fatalf("queued form creation: %v", err)
	}
	worker.session.RevertClock++
	if _, err := worker.inputPosition(t.Context(), nil, in, view, domain.AgentState{}); rejectionCode(err) != public.CodeClockConflict {
		t.Fatalf("creation crossed a revert: %v", err)
	}
}

func TestManagedProgressFollowsOnlyItsReacquiredOwner(t *testing.T) {
	t.Parallel()
	t.Run("client", func(t *testing.T) { checkReacquiredOwner(t, store.ScopeClient) })
	t.Run("system", func(t *testing.T) { checkReacquiredOwner(t, store.ScopeSystem) })
}

func checkReacquiredOwner(t *testing.T, scope store.ControlDeduplicationScope) {
	t.Helper()
	otherScope := store.ScopeClient
	if scope == store.ScopeClient {
		otherScope = store.ScopeSystem
	}
	for _, tc := range []struct {
		name   string
		change func(*turn, *store.TurnControl, *turncontrol.Input)
		allow  bool
	}{
		{"previous lease", nil, true},
		{"original lease", func(_ *turn, c *store.TurnControl, _ *turncontrol.Input) { c.ExpectedTurnClock = 2 }, true},
		{"before owner", func(_ *turn, c *store.TurnControl, _ *turncontrol.Input) { c.ExpectedTurnClock = 1 }, false},
		{"future clock", func(_ *turn, c *store.TurnControl, _ *turncontrol.Input) { c.ExpectedTurnClock = 5 }, false},
		{"other owner", func(_ *turn, _ *store.TurnControl, in *turncontrol.Input) { in.Predecessor = "other" }, false},
		{"idle note", func(_ *turn, _ *store.TurnControl, in *turncontrol.Input) { in.Predecessor = "" }, false},
		{"customer note", func(_ *turn, _ *store.TurnControl, in *turncontrol.Input) { in.ManagedRevertClock = nil }, false},
		{"reverted", func(_ *turn, _ *store.TurnControl, in *turncontrol.Input) { in.ManagedRevertClock = new(int64(1)) }, false},
		{"system delivery", func(_ *turn, c *store.TurnControl, _ *turncontrol.Input) { c.Scope = store.ScopeSystem }, false},
		{"different worker scope", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.scope = otherScope }, false},
		{"different owner scope", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.Scope = otherScope }, false},
		{"different system origin", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) {
			w.session.SystemOriginTurnClock = new(int64(2))
		}, false},
		{"wrong published revision", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.ActiveTarget.RevertClock++ }, false},
		{"inactive owner", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.Running = false }, false},
		{"different current", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.MessageID = "other" }, false},
		{"closed baseline", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.baseline.TurnOpen = false }, false},
		{"missing clocks", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.ActiveTarget = nil }, false},
		{"stale publication", func(w *turn, _ *store.TurnControl, _ *turncontrol.Input) { w.mirror.ActiveTarget.TurnClock = 3 }, false},
		{"resume", func(_ *turn, _ *store.TurnControl, in *turncontrol.Input) {
			in.Command.Kind = turncontrol.CommandResume
		}, false},
	} {
		w := turn{
			messageID: "owner", scope: scope,
			session:  domain.Session{TurnClock: 4, TurnOpen: true},
			baseline: openBaseline{TurnClock: 3, TurnOpen: true},
			mirror: store.TurnSnapshot{
				MessageID: "owner", Scope: scope, Running: true,
				ActiveTarget: &store.InternalTurnTarget{OriginTurnClock: 2, TurnClock: 4},
			},
		}
		if scope == store.ScopeSystem {
			w.session.SystemOriginTurnClock = new(int64(1))
			w.mirror.ActiveTarget.OriginTurnClock = 1
		}
		c := store.TurnControl{Scope: store.ScopeClient, MessageID: "note", ExpectedTurnClock: 3}
		in := turncontrol.Input{
			Command:     &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: "working"},
			Predecessor: w.messageID, ManagedRevertClock: new(int64),
		}
		if tc.change != nil {
			tc.change(&w, &c, &in)
		}
		if stale := w.staleCommand(c, in); stale == tc.allow {
			t.Errorf("%s: stale=%t, want %t", tc.name, stale, !tc.allow)
		}
	}
}

func TestQueuedCommandAfterStoppedTurn(t *testing.T) {
	worker := turn{messageID: "m1", session: domain.Session{TurnClock: 3, TurnOpen: true}}
	followUp := turncontrol.Input{Text: "follow up", Predecessor: worker.messageID}
	message := store.TurnControl{MessageID: "m2", ExpectedTurnClock: worker.session.TurnClock}
	switchModel := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}}
	control := store.TurnControl{MessageID: "switch", ExpectedTurnClock: worker.session.TurnClock}
	if worker.staleCommand(control, switchModel) {
		t.Fatal("switch belongs to the running turn")
	}

	// Stopping m1 leaves both entries queued. Only m2 can start the next turn.
	worker.session.TurnClock++
	if worker.staleCommand(message, followUp) {
		t.Fatal("admitted follow-up was rejected")
	}
	worker.messageID = message.MessageID
	if !worker.staleCommand(control, switchModel) {
		t.Fatal("the old switch would cancel m2")
	}
	if code, join := staleReceipt(nil); code != public.CodeClockConflict || join {
		t.Fatalf("unapplied switch: code=%q join=%t", code, join)
	}
	worker.messageID = control.MessageID
	if worker.staleCommand(control, switchModel) {
		t.Fatal("the command that opened the turn must be replayable")
	}
}

func TestSettledCommandAfterClockAdvance(t *testing.T) {
	settled := func(payload domain.CommitPayload) (string, bool) {
		return staleReceipt(new(decideControl([]domain.CommitRecord{{CommitType: payload.CommitType(), Payload: payload}})))
	}
	if code, join := settled(domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}); code != "" || !join {
		t.Fatalf("committed resume: code=%q join=%t", code, join)
	}
	if code, join := settled(domain.DiagnosticLogPayload{Code: llm.CodeProviderDisabled}); code != llm.CodeProviderDisabled || join {
		t.Fatalf("rejected resume: code=%q join=%t", code, join)
	}
	if code, join := settled(domain.ProgressNotePayload{Message: "working"}); code != "" || join {
		t.Fatalf("committed progress: code=%q join=%t", code, join)
	}
}

func TestStandaloneNonJoiningReceiptAlwaysStopsTurn(t *testing.T) {
	t.Parallel()
	// A standalone non-joining control must settle via errCommandDone without Acking
	// or sliding into drive().step(), regardless of whether the session state is terminal.
	worker := turn{messageID: "cmd-1", result: store.TurnResult{Clock: 3, Code: public.CodeClockConflict, Notice: "prior failure"}}
	entry := store.TurnControl{MessageID: worker.messageID, Scope: store.ScopeClient}
	if err := worker.receipt(t.Context(), entry, "", false); !errors.Is(err, errCommandDone) {
		t.Fatalf("standalone non-joining receipt = %v, want errCommandDone", err)
	}
	if worker.result != (store.TurnResult{}) {
		t.Fatalf("standalone receipt inherited a turn result: %+v", worker.result)
	}
	if err := worker.receipt(t.Context(), entry, public.CodeInvalidInput, true); !errors.Is(err, errCommandDone) {
		t.Fatalf("standalone rejected joining receipt = %v, want errCommandDone", err)
	}
	if worker.result != (store.TurnResult{Code: public.CodeInvalidInput}) {
		t.Fatalf("rejected receipt = %+v, want only %q", worker.result, public.CodeInvalidInput)
	}
}

func TestReceiptPreservesIntent(t *testing.T) {
	t.Parallel()
	settings := domain.LlmSettingsSnapshotPayload{Model: "next"}
	resumed := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	for _, tc := range []struct {
		name  string
		group []domain.CommitPayload
		want  controlDecision
	}{
		{"config on active work", []domain.CommitPayload{settings, domain.ContinuationInvalidPayload{Reason: "configuration changed"}, resumed}, controlDecision{join: true}},
		{"config on an idle session", []domain.CommitPayload{settings}, controlDecision{}},
		{"config that cancels work", []domain.CommitPayload{settings, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}, controlDecision{}},
		{"compact on active work", []domain.CommitPayload{domain.CompactionHandoffPayload{}, resumed}, controlDecision{join: true}},
		{"compact on an idle session", []domain.CommitPayload{domain.CompactionHandoffPayload{}, domain.CompletedSuccessPayload{}}, controlDecision{}},
		{"compact on an idle ACP session", []domain.CommitPayload{domain.ContinuationACPPayload{}}, controlDecision{}},
		{"rejected", []domain.CommitPayload{domain.DiagnosticLogPayload{Code: public.CodeInvalidInput}}, controlDecision{code: public.CodeInvalidInput}},
	} {
		group := make([]domain.CommitRecord, len(tc.group))
		for i, payload := range tc.group {
			group[i] = domain.CommitRecord{CommitIndex: 5, PartIndex: int32(i), CommitType: payload.CommitType(), Payload: payload}
		}
		decision := decideControl(group)
		if code, join := staleReceipt(&decision); decision != tc.want || code != tc.want.code || join != tc.want.join {
			t.Errorf("%s: %+v, code=%q join=%t", tc.name, decision, code, join)
		}
		// A lost receipt must settle as the live path does. A continuation
		// belongs to its turn; anything else has no turn of its own.
		done := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
		for _, open := range []bool{false, true} {
			for _, stopBound := range []bool{false, true} {
				w := turn{result: store.TurnResult{Code: "previous"}}
				session := domain.Session{TurnClock: 4, TurnOpen: open}
				settled, err := w.recoverControl(t.Context(), dbtest.FakeTx(), session, &decision, done, stopBound)
				want := store.TurnResult{Code: tc.want.code}
				if tc.want.join {
					want.Clock = session.TurnClock
				}
				if pending := tc.want.join && (open || stopBound); err != nil || settled == pending || settled && w.result != want {
					t.Errorf("%s, open=%t stop=%t: settled=%t result=%+v, %v", tc.name, open, stopBound, settled, w.result, err)
				}
			}
		}
	}
}
