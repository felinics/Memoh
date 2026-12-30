package sessionoperator

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestChildAnswerReceiptUsesAdmissionWithoutFakeAnsweredItem(t *testing.T) {
	t.Parallel()
	childID := public.NewSessionID()
	childConv := uuid.NewV7()
	msgID := uuid.NewV7().String()
	child := domain.Session{ID: childID, Title: "worker", RevertClock: 3}

	res := childAnswerReceipt(child, childConv, 3, msgID, 17)
	if len(res.Items) != 0 {
		t.Fatalf("answer receipt must not fabricate answered items: %+v", res.Items)
	}
	if res.Admission == nil {
		t.Fatal("answer receipt missing Admission")
	}
	wantEv, err := eventbuspub.AskAnsweredAt(childID, 3, 17)
	if err != nil {
		t.Fatal(err)
	}
	got := *res.Admission
	if got.MessageID != msgID || got.ConversationID != childConv.String() || got.AskID != 17 ||
		got.RevertClock != 3 || got.ResolvedEventID != wantEv.String() {
		t.Fatalf("unexpected admission receipt: %+v", got)
	}
	if res.RevertClock != 3 || res.ConversationID != childConv.String() || res.AnsweredMessageID != msgID {
		t.Fatalf("unexpected legacy top-level fields: %+v", res)
	}
}

func TestRevertConversationResumeChecksBeforeTruncation(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	pool := conversationPool(t)
	st := store.New()

	// Missing turns/enqueue rejects Resume=true before touching history.
	noCoord := New(pool, st, nil, nil, nil)
	_, err := noCoord.RevertConversation(ctx, tenant, actor, op.RevertRequest{
		ConversationID:      conv.String(),
		ExpectedRevertClock: 0,
		TargetCommitIndex:   1,
		Resume:              true,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)

	// Missing enqueue alone must also reject before truncation.
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	noWake := New(pool, st, turns, nil, nil)
	_, err = noWake.RevertConversation(ctx, tenant, actor, op.RevertRequest{
		ConversationID:      conv.String(),
		ExpectedRevertClock: 0,
		TargetCommitIndex:   1,
		Resume:              true,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
}

func TestRevertPostCommitErrorMetadata(t *testing.T) {
	t.Parallel()
	resumeID := uuid.NewV7().String()

	rejected := revertPostCommitError(
		apperr.New(apperr.KindConflict, public.CodeClockConflict, "conflict").WithRetryable(true),
		4, resumeID, "rejected", apperr.KindConflict, public.CodeClockConflict,
		"conversation reverted, but resume was rejected",
	)
	ae := apperrtest.RequireError(t, rejected, apperr.KindConflict, public.CodeClockConflict)
	if ae.Retryable {
		t.Fatal("post-revert error must not mark the revert retryable")
	}
	if ae.Fields["revert_committed"] != true || ae.Fields["revert_clock"] != int64(4) ||
		ae.Fields["resume_message_id"] != resumeID || ae.Fields["resume_outcome"] != "rejected" {
		t.Fatalf("unexpected rejected metadata: %+v", ae.Fields)
	}

	unknown := revertPostCommitError(
		errors.New("wake timeout"),
		5, resumeID, "unknown", apperr.KindDependency, public.CodeWakeupEnqueueFailed,
		"conversation reverted, but resume wake failed",
	)
	ue := apperrtest.RequireError(t, unknown, apperr.KindDependency, public.CodeWakeupEnqueueFailed)
	if ue.Retryable {
		t.Fatal("unknown post-revert wake error must not mark the revert retryable")
	}
	if ue.Fields["revert_committed"] != true || ue.Fields["revert_clock"] != int64(5) ||
		ue.Fields["resume_message_id"] != resumeID || ue.Fields["resume_outcome"] != "unknown" {
		t.Fatalf("unexpected unknown metadata: %+v", ue.Fields)
	}

	readFail := revertPostCommitError(
		errors.New("db disconnect"),
		6, "", "", apperr.KindDependency, public.CodeStoreFailed,
		"conversation reverted, but post-revert state could not be read",
	)
	re := apperrtest.RequireError(t, readFail, apperr.KindDependency, public.CodeStoreFailed)
	if re.Fields["revert_committed"] != true || re.Fields["revert_clock"] != int64(6) {
		t.Fatalf("unexpected snapshot read failure metadata: %+v", re.Fields)
	}
	if _, exists := re.Fields["resume_message_id"]; exists {
		t.Fatalf("unexpected resume_message_id when resume was not requested: %+v", re.Fields)
	}
	if _, exists := re.Fields["resume_outcome"]; exists {
		t.Fatalf("unexpected resume_outcome when resume was not requested: %+v", re.Fields)
	}

	if !isDefiniteRejection(apperr.New(apperr.KindConflict, public.CodeClockConflict, "conflict")) {
		t.Fatal("conflict must classify as definite rejection")
	}
	if isDefiniteRejection(errors.New("network timeout")) {
		t.Fatal("transport error must classify as unknown outcome")
	}
}

func TestRevertConversationResumeWakeFailureReportsCommitted(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	sessionID := seedClosedRevertableSession(t, pool, st, tenant, actor, conv)

	svc := New(pool, st, turns, func(context.Context, domain.WakeupRequest) error {
		return errors.New("queue unreachable")
	}, nil)
	_, err := svc.RevertConversation(ctx, tenant, actor, op.RevertRequest{
		ConversationID:      conv.String(),
		ExpectedRevertClock: 0,
		TargetCommitIndex:   1,
		Resume:              true,
	})
	ae := apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeWakeupEnqueueFailed)
	if ae.Retryable || ae.Fields["revert_committed"] != true || ae.Fields["revert_clock"] != int64(1) ||
		ae.Fields["resume_outcome"] != "unknown" {
		t.Fatalf("unexpected post-revert wake failure: code=%s fields=%+v retryable=%t", ae.Code, ae.Fields, ae.Retryable)
	}
	resumeID, ok := ae.Fields["resume_message_id"].(string)
	if !ok || resumeID == "" {
		t.Fatalf("missing or non-string resume_message_id: fields=%+v", ae.Fields)
	}
	if _, parseErr := uuid.Parse(resumeID); parseErr != nil {
		t.Fatalf("invalid resume_message_id %q: %v", resumeID, parseErr)
	}

	var live domain.Session
	if readErr := pool.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		var loadErr error
		live, loadErr = st.GetSession(rCtx, r, tenant, sessionID)
		return loadErr
	}); readErr != nil {
		t.Fatal(readErr)
	}
	if live.RevertClock != 1 || live.HeadCommitIndex != 1 {
		t.Fatalf("expected committed revert at rev=1 head=1, got rev=%d head=%d", live.RevertClock, live.HeadCommitIndex)
	}
}

func seedClosedRevertableSession(t *testing.T, pool *db.Pool, st *store.Store, tenant, actor, conv uuid.UUID) public.SessionID {
	t.Helper()
	sessionID, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	ctx := customerContext(t.Context(), tenant, actor)
	if err = pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		now := time.Now().UTC()
		providerID := llm.NewProviderID()
		if _, provErr := st.CreateProvider(txCtx, tx, store.ProviderRecord{
			ID:          providerID,
			TenantID:    tenant,
			DisplayName: "test-provider",
			Protocol:    llm.ProtocolResponses,
			ConfigJSON:  []byte(`{"base_url":"https://example.invalid/v1","default_model":"model"}`),
			ModelsJSON:  []byte(`[{"id":"model","context_window":256000}]`),
			AuthMode:    llm.AuthModeNone,
			Enabled:     true,
			CreatedAt:   now,
			UpdatedAt:   now,
		}); provErr != nil {
			return provErr
		}
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: providerID, Protocol: llm.ProtocolResponses, Model: "model"}
		msg := domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}}}
		opened, _, createErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			ID: sessionID, TenantID: tenant, ActorID: &actor, ConversationID: &conv,
		}, []store.CommitInput{{Payload: settings}, {Payload: msg}})
		if createErr != nil {
			return createErr
		}
		_, stopErr := st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: tenant, SessionID: sessionID, Fence: opened.Fence()})
		return stopErr
	}); err != nil {
		t.Fatal(err)
	}
	return sessionID
}
