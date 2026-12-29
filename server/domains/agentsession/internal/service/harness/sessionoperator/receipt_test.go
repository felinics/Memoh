package sessionoperator

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestConversationChecksOffPageMessageIDs(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	svc := &Operator{store: store.New(), pool: pool}
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	id, idErr := turncontrol.SessionID(tenant, actor, conversation.String())
	if idErr != nil {
		t.Fatal(idErr)
	}
	written, missing := uuid.NewV7().String(), uuid.NewV7().String()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model"}
	msg := domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "same text"}}}
	err := pool.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		if _, err := svc.store.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: tenant, ID: id}); err != nil {
			return err
		}
		if err := svc.store.SetConversationOwner(ctx, tx, tenant, actor, conversation, id); err != nil {
			return err
		}
		current, err := svc.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: id})
		if err != nil {
			return err
		}
		if _, err = svc.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: id, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: settings, SourceEventID: "settings:" + written}, {Payload: msg, SourceEventID: written}},
		}); err != nil {
			return err
		}
		for range historyPageSize {
			if _, writeErr := svc.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: id, Fence: current.Fence(),
				Commits: []store.CommitInput{{Payload: msg, SourceEventID: uuid.NewV7().String()}},
			}); writeErr != nil {
				return writeErr
			}
		}
		_, stopErr := svc.store.StopTurn(ctx, tx, store.StopTurnParams{TenantID: tenant, SessionID: id, Fence: current.Fence()})
		return stopErr
	})
	if err != nil {
		t.Fatal(err)
	}
	req := op.ConversationRequest{ConversationID: conversation.String(), CheckMessageIDs: []string{written, missing}}
	page, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || page.State.TurnOpen || page.State.CanAppend || page.NextBefore == nil || !slices.Equal(page.RecordedMessageIDs, []string{written}) {
		t.Fatalf("off-page input: recorded=%v state=%+v before=%v err=%v", page.RecordedMessageIDs, page.State, page.NextBefore, err)
	}
	for _, item := range page.Items {
		if user, ok := item.Content.(op.UserMessage); ok && user.MessageID == written {
			t.Fatal("original message is still on the latest page")
		}
	}
	o, err := svc.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	state, err := o.State(ctx, req.ConversationID)
	if err != nil || !state.Initialized || state.ConversationID != req.ConversationID || state.Settings.Model != settings.Model || !reflect.DeepEqual(state, page.State) {
		t.Fatalf("history and observation disagree: %+v vs %+v, %v", page.State, state, err)
	}
	req.ExpectedRevertClock, req.KnownHeadCommitIndex = &state.RevertClock, &state.HeadCommitIndex
	same, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || !same.Unchanged || len(same.Items) != 0 || !slices.Equal(same.RecordedMessageIDs, []string{written}) || !reflect.DeepEqual(same.State, state) {
		t.Fatalf("conditional receipt: %+v, %v", same, err)
	}
	req.Before, req.KnownHeadCommitIndex = page.NextBefore, nil
	older, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || older.Unchanged || older.NextBefore != nil || len(older.Items) != 1 ||
		!reflect.DeepEqual(older.Items[0].Content, op.UserMessage{MessageID: written, Text: "same text"}) || !reflect.DeepEqual(older.State, state) {
		t.Fatalf("older window: %+v, %v", older, err)
	}
	req.ExpectedRevertClock = new(state.RevertClock + 1)
	_, err = svc.GetConversation(ctx, tenant, actor, req)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	req.ExpectedRevertClock, req.Before = &state.RevertClock, &public.CommitPos{CommitIndex: state.HeadCommitIndex + 1}
	_, err = svc.GetConversation(ctx, tenant, actor, req)
	_ = apperrtest.RequireViolation(t, err, "before", apperr.ViolationOutOfRange)
	req.Before, req.CheckMessageIDs = nil, []string{"settings:" + written}
	_, err = svc.GetConversation(ctx, tenant, actor, req)
	_ = apperrtest.RequireViolation(t, err, "check_message_ids", apperr.ViolationInvalidFormat)
}
