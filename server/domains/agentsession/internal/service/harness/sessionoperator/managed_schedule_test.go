package sessionoperator

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func scheduleTestSealer(t *testing.T) *pagination.Sealer {
	t.Helper()
	kr, err := crypto.NewKeyring("v1", []byte("test-cursor-sealer-key-32-bytes!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		t.Fatal(err)
	}
	return sealer
}

func TestManagedScheduleCursorPinsConversationAndRevision(t *testing.T) {
	t.Parallel()
	sealer := scheduleTestSealer(t)
	target := store.ScheduleTarget{Tenant: uuid.NewV7(), Owner: uuid.NewV7(), Conversation: uuid.NewV7(), ExpectedRevertClock: new(int64)}
	first, err := managedSchedulePlan(sealer, target, "")
	if err != nil {
		t.Fatal(err)
	}
	cur := pagination.NullableTimeUUIDCursor(nil, uuid.NewV7())
	cur.Dir = pagination.DirectionForward
	token, err := sealer.Seal(cur, first.Scope)
	if err != nil {
		t.Fatal(err)
	}
	same, err := managedSchedulePlan(sealer, target, token)
	if err != nil || same.Cursor == nil || !same.Cursor.IsNull || *same.Cursor.UUID != *cur.UUID {
		t.Fatalf("paused schedule cursor: %v", err)
	}
	other := target
	other.Conversation = uuid.NewV7()
	if _, err = managedSchedulePlan(sealer, other, token); err == nil {
		t.Fatal("another conversation accepted this cursor")
	}
	target.ExpectedRevertClock = new(int64(1))
	if _, err = managedSchedulePlan(sealer, target, token); err == nil {
		t.Fatal("a later history revision accepted this cursor")
	}
}

func TestManagedScheduleFencesBeforeReplayingReceipt(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	ctx := t.Context()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(),
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: workspace.NewExecutionID().String(),
	}
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	caller.SessionID = id.String()
	s := New(pool, store.New(), nil, nil, nil).WithCursorSealer(scheduleTestSealer(t))
	var view managedAskView
	err = pool.WithinTenantTx(ctx, caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		ask := op.ManagedAskRequest{MessageID: uuid.NewV7().String(), Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which?"}}}}
		if seedErr := seedManagedAsks(ctx, tx, caller, id, conversation, ask); seedErr != nil {
			return seedErr
		}
		session, readErr := s.store.GetSession(ctx, tx, caller.TenantID, id)
		if readErr != nil {
			return readErr
		}
		view.session = session
		view.conversation, readErr = s.checkManagedOwner(ctx, tx, caller, session)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	create := op.ManagedRequest{
		Path: "schedule create", MessageID: uuid.NewV7().String(), DelaySeconds: new(int64(60)),
		Description: "private description", Message: "private message",
	}
	created, err := s.managedSchedule(ctx, caller, view, create)
	var item managedScheduleItem
	if err != nil || json.Unmarshal(created, &item, json.RejectUnknownMembers(true)) != nil ||
		!item.Enabled || item.NextTriggerAt.IsZero() || item.ScheduleID == "" ||
		item.Description != "private description" || item.Message != "private message" || item.At.IsZero() {
		t.Fatalf("invalid schedule status: %s, %v", created, err)
	}
	list := op.ManagedRequest{Path: "schedule list"}
	page, err := s.managedSchedule(ctx, caller, view, list)
	if err != nil || string(page) != `{"items":[`+string(created)+`]}` {
		t.Fatalf("list must return only the original status: %v", err)
	}
	if replay, replayErr := s.managedSchedule(ctx, caller, view, create); replayErr != nil || !bytes.Equal(created, replay) {
		t.Fatalf("relative trigger changed on replay: %v", replayErr)
	}
	other := create
	other.Message = "changed"
	_, err = s.managedSchedule(ctx, caller, view, other)
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	mismatch := view
	mismatch.conversation = uuid.NewV7()
	_, err = s.managedSchedule(ctx, caller, mismatch, create)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Adding a precondition changes the intent even if the clock matches.
	pinned := create
	pinned.Clock = &view.session.TurnClock
	_, err = s.managedSchedule(ctx, caller, view, pinned)
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	pinned.MessageID = uuid.NewV7().String()
	original, err := s.managedSchedule(ctx, caller, view, pinned)
	if err != nil {
		t.Fatal(err)
	}
	later := view
	err = pool.WithinTenantTx(ctx, caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var beginErr error
		later.session, beginErr = s.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: caller.TenantID, SessionID: id})
		return beginErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if replay, replayErr := s.managedSchedule(ctx, caller, later, pinned); replayErr != nil || !bytes.Equal(original, replay) {
		t.Fatalf("exact retry lost its receipt after a later turn: %v", replayErr)
	}
	other = pinned
	other.Clock = &later.session.TurnClock
	_, err = s.managedSchedule(ctx, caller, later, other)
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	// A fresh key must still meet the clock under lock, even if the turn
	// advanced after the caller verified the originating execution.
	stale := pinned
	stale.MessageID = uuid.NewV7().String()
	_, err = s.managedSchedule(ctx, caller, view, stale)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	err = pool.WithinTenantTx(ctx, caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		current, readErr := s.store.GetSession(ctx, tx, caller.TenantID, id)
		if readErr != nil {
			return readErr
		}
		_, revertErr := s.store.RevertTo(ctx, tx, store.RevertToParams{
			TenantID: caller.TenantID, SessionID: id, Fence: current.Fence(), TargetCommitIndex: current.HeadCommitIndex,
		})
		return revertErr
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []op.ManagedRequest{create, pinned, list} {
		out, staleErr := s.managedSchedule(ctx, caller, view, req)
		_ = apperrtest.RequireCode(t, staleErr, authctx.CodeForbidden)
		if len(out) != 0 {
			t.Fatal("stale origin received schedule evidence")
		}
	}
}
