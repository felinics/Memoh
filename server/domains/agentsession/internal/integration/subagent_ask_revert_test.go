package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestSubagentAskRevertRequeuesAndSeparatesEventRevisions(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	st := env.Store.WithCompletionIntentsEnabled(true)
	bus := eventbus.New(env.EventPool, store.NewEventStore(), nil, eventbus.Config{})
	relay := eventbus.NewDynamicEventRelay(nil, env.PrimaryPools.Worker, st, bus, nil, eventbus.DynamicRelayConfig{})
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID := seedParentAndChildSessions(t, env.PrimaryPools.Worker, st, tenantID, now)

	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "q1", Question: "Proceed?"},
		{ID: "secret", Question: "Token?", IsSecret: true},
	}}
	var (
		askID          int64
		askCommitIndex int64
		answeredAt     time.Time
		childRev0      domain.Session
		childRev1      domain.Session
	)
	if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		childRev0, txErr = st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if txErr != nil {
			return txErr
		}
		if _, txErr = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: childRev0.Fence(), Now: now,
			Commits: []store.CommitInput{{
				Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock"},
			}},
		}); txErr != nil {
			return txErr
		}
		childRev0, txErr = st.GetSession(txCtx, tx, tenantID, childID)
		if txErr != nil {
			return txErr
		}
		if txErr = st.CreateAskLocked(txCtx, tx, childRev0, uuid.NewV7().String(), &op.CreateAskCommand{Form: form}); txErr != nil {
			return txErr
		}
		childRev0, txErr = st.GetSession(txCtx, tx, tenantID, childID)
		if txErr != nil {
			return txErr
		}
		askCommitIndex = childRev0.HeadCommitIndex
		snap, snapErr := st.AskSnapshot(txCtx, tx, childRev0)
		if snapErr != nil || len(snap.Entries) != 1 {
			return fmt.Errorf("expected single pending ask: %+v %w", snap, snapErr)
		}
		askID = snap.Entries[0].AskID

		ansCmd := &op.AnswerCommand{
			AskID:               askID,
			ExpectedRevertClock: childRev0.RevertClock,
			ExpectedTurnClock:   childRev0.TurnClock,
			Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
				"q1":     {UserNote: new("yes")},
				"secret": {UserNote: new("super-secret-value")},
			}},
		}
		commits, buildErr := st.AnswerCommits(txCtx, tx, childRev0, uuid.NewV7().String(), ansCmd)
		if buildErr != nil {
			return buildErr
		}
		for _, c := range commits {
			if snapPayload, ok := c.Payload.(domain.AskUserSnapshotPayload); ok {
				for _, entry := range snapPayload.Entries {
					if entry.AskID == askID && entry.Answer != nil {
						answeredAt = entry.Answer.AnsweredAt.UTC()
					}
				}
			}
		}
		_, txErr = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: childRev0.Fence(), CloseTurn: true, Now: now.Add(time.Second),
			Commits: commits,
		})
		return txErr
	}); err != nil {
		t.Fatal(err)
	}

	evRev0, err := eventbuspub.AskAnsweredAt(childID, 0, askID)
	if err != nil {
		t.Fatal(err)
	}
	evRev1, err := eventbuspub.AskAnsweredAt(childID, 1, askID)
	if err != nil {
		t.Fatal(err)
	}
	if err = relay.RelayEvent(ctx, tenantID, evRev0.String()); err != nil {
		t.Fatalf("relay revision-0 ask_answered: %v", err)
	}

	// Verify the durable dynamic event intent captured the snapshot timestamp and redacted secrets.
	waitRev1 := domain.EventWaitKey{TenantID: tenantID, SessionID: childID, InstanceID: "wait-rev1"}
	reg, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait:      waitRev1,
		EventIDs:  []string{evRev1.String()},
		TimeoutAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("register rev1 wait: %v", err)
	}
	if reg.Event != nil {
		t.Fatalf("revision-0 answered occurrence must not satisfy revision-1 wait: %+v", reg.Event)
	}
	regRev0, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait:      domain.EventWaitKey{TenantID: tenantID, SessionID: childID, InstanceID: "wait-rev0"},
		EventIDs:  []string{evRev0.String()},
		TimeoutAt: now.Add(time.Hour),
	})
	if err != nil || regRev0.Event == nil {
		t.Fatalf("expected revision-0 event occurrence: res=%+v err=%v", regRev0, err)
	}
	var payload domain.AskAnsweredEventPayload
	if unmarshalErr := json.Unmarshal(regRev0.Event.Payload, &payload); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if answeredAt.IsZero() {
		t.Fatal("snapshot did not record answered_at timestamp")
	}
	if !payload.AnsweredAt.Equal(answeredAt) {
		t.Fatalf("answered_at = %v, want snapshot timestamp %v", payload.AnsweredAt, answeredAt)
	}
	if payload.Response == nil || payload.Response.Answers["secret"].UserNote != nil {
		t.Fatalf("secret answer leaked in relayed payload: %+v", payload.Response)
	}

	// Revert child back to the pending ask commit; the store must requeue a revision-1 parent notification.
	if err = env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		latest, readErr := st.GetSession(txCtx, tx, tenantID, childID)
		if readErr != nil {
			return readErr
		}
		var revErr error
		childRev1, revErr = st.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID:          tenantID,
			SessionID:         childID,
			Fence:             latest.Fence(),
			TargetCommitIndex: askCommitIndex,
			AllowClosedTurn:   true,
			Now:               now.Add(2 * time.Second),
		})
		return revErr
	}); err != nil {
		t.Fatal(err)
	}
	if childRev1.RevertClock != 1 {
		t.Fatalf("expected child revert_clock=1, got %d", childRev1.RevertClock)
	}
	wantNotifID := fmt.Sprintf("subagent_ask:%s:1:%d", childID.String(), askID)
	if err = env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		notif, found, getErr := st.GetSubagentNotification(rCtx, r, tenantID, parentID, wantNotifID)
		if getErr != nil || !found {
			return fmt.Errorf("missing requeued subagent ask notification %q: found=%t err=%w", wantNotifID, found, getErr)
		}
		if notif.Kind != domain.SubagentNotificationKindAsk || notif.ChildSessionID != childID {
			return fmt.Errorf("unexpected requeued notification: %+v", notif)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Managed answer retry without an explicit turn clock must still succeed after child turn_clock advances.
	ansMsgID := uuid.NewV7().String()
	ansResp := op.AskResponse{Answers: map[string]op.QuestionAnswer{
		"q1":     {UserNote: new("retry-yes")},
		"secret": {UserNote: new("retry-secret")},
	}}
	var answeredAtRev1 time.Time
	if err = env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, openErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now.Add(3 * time.Second)})
		if openErr != nil {
			return openErr
		}
		commits, buildErr := st.AnswerCommits(txCtx, tx, open, ansMsgID, &op.AnswerCommand{
			AskID:               askID,
			ExpectedRevertClock: 1,
			ExpectedTurnClock:   open.TurnClock,
			Response:            ansResp,
		})
		if buildErr != nil {
			return buildErr
		}
		for _, c := range commits {
			if snapPayload, ok := c.Payload.(domain.AskUserSnapshotPayload); ok {
				for _, entry := range snapPayload.Entries {
					if entry.AskID == askID && entry.Answer != nil {
						answeredAtRev1 = entry.Answer.AnsweredAt.UTC()
					}
				}
			}
		}
		if _, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now.Add(3 * time.Second),
			Commits: commits,
		}); appErr != nil {
			return appErr
		}
		// Advance the child's turn clock beyond the original answer submission clock.
		nextTurn, nextErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now.Add(4 * time.Second)})
		if nextErr != nil {
			return nextErr
		}
		_, stopErr := st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: tenantID, SessionID: childID, Fence: nextTurn.Fence(), Now: now.Add(4 * time.Second)})
		return stopErr
	}); err != nil {
		t.Fatal(err)
	}
	if err = relay.RelayEvent(ctx, tenantID, evRev1.String()); err != nil {
		t.Fatalf("relay revision-1 ask_answered: %v", err)
	}
	gotRev1, found, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{
		Wait:    waitRev1,
		EventID: evRev1.String(),
	})
	if err != nil || !found {
		t.Fatalf("expected revision-1 event bound to waitRev1: found=%t err=%v", found, err)
	}
	var payloadRev1 domain.AskAnsweredEventPayload
	if unmarshalErr := json.Unmarshal(gotRev1.Payload, &payloadRev1); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if payloadRev1.RevertClock != 1 {
		t.Fatalf("revision-1 revert_clock = %d, want 1", payloadRev1.RevertClock)
	}
	if answeredAtRev1.IsZero() {
		t.Fatal("revision-1 snapshot did not record answered_at timestamp")
	}
	if !payloadRev1.AnsweredAt.Equal(answeredAtRev1) {
		t.Fatalf("revision-1 answered_at = %v, want snapshot timestamp %v", payloadRev1.AnsweredAt, answeredAtRev1)
	}
	if payloadRev1.Response == nil || payloadRev1.Response.Answers["q1"].UserNote == nil ||
		*payloadRev1.Response.Answers["q1"].UserNote != "retry-yes" {
		t.Fatalf("unexpected revision-1 answer payload: %+v", payloadRev1.Response)
	}
	if payloadRev1.Response.Answers["secret"].UserNote != nil {
		t.Fatalf("secret answer leaked in revision-1 payload: %+v", payloadRev1.Response)
	}
	// Revision-0 listener must remain pinned to the original occurrence.
	gotRev0, found, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{
		Wait:    domain.EventWaitKey{TenantID: tenantID, SessionID: childID, InstanceID: "wait-rev0"},
		EventID: evRev0.String(),
	})
	if err != nil || !found {
		t.Fatalf("revision-0 listener was lost or cleared: found=%t err=%v", found, err)
	}
	var payloadRev0After domain.AskAnsweredEventPayload
	if unmarshalErr := json.Unmarshal(gotRev0.Payload, &payloadRev0After); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if payloadRev0After.RevertClock != 0 || !payloadRev0After.AnsweredAt.Equal(answeredAt) ||
		payloadRev0After.Response == nil || payloadRev0After.Response.Answers["q1"].UserNote == nil ||
		*payloadRev0After.Response.Answers["q1"].UserNote != "yes" ||
		payloadRev0After.Response.Answers["secret"].UserNote != nil {
		t.Fatalf("revision-0 payload was overwritten: %+v", payloadRev0After)
	}
	if err := env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		live, readErr := st.GetSession(rCtx, r, tenantID, childID)
		if readErr != nil {
			return readErr
		}
		strictCmd := &op.AnswerCommand{
			AskID:               askID,
			ExpectedRevertClock: 1,
			ExpectedTurnClock:   live.TurnClock,
			Response:            ansResp,
		}
		if _, strictErr := st.CheckAskSource(rCtx, r, live, ansMsgID, strictCmd); strictErr == nil {
			return errors.New("strict CheckAskSource unexpectedly ignored mismatched turn clock")
		} else {
			_ = apperrtest.RequireCode(t, strictErr, public.CodeClockConflict)
		}
		matched, managedErr := st.CheckManagedAnswerSource(rCtx, r, live, ansMsgID, strictCmd)
		if managedErr != nil || !matched {
			return fmt.Errorf("CheckManagedAnswerSource = (%t, %w), want (true, nil)", matched, managedErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
