package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestValidateCreateSessionParamsRejectsNilOwnerUUIDs(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	session := public.NewSessionID()
	valid := uuid.NewV7()
	nilUUID := uuid.Nil()

	for _, tc := range []struct {
		name   string
		params CreateSessionParams
		wantOK bool
	}{
		{"unowned", CreateSessionParams{TenantID: tenant, ID: session}, true},
		{"owned valid", CreateSessionParams{TenantID: tenant, ID: session, ActorID: &valid, ConversationID: &valid}, true},
		{"missing conversation", CreateSessionParams{TenantID: tenant, ID: session, ActorID: &valid}, false},
		{"nil actor pointer value", CreateSessionParams{TenantID: tenant, ID: session, ActorID: &nilUUID, ConversationID: &valid}, false},
		{"nil conversation pointer value", CreateSessionParams{TenantID: tenant, ID: session, ActorID: &valid, ConversationID: &nilUUID}, false},
	} {
		err := validateCreateSessionParams(tc.params)
		if (err == nil) != tc.wantOK {
			t.Errorf("%s: validateCreateSessionParams err = %v, wantOK = %t", tc.name, err, tc.wantOK)
		}
	}
}

func TestSettingsControlReceipt(t *testing.T) {
	t.Parallel()
	const source = "control:switch"
	settings := CommitInput{Payload: domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "next",
	}}
	invalid := CommitInput{Payload: domain.ContinuationInvalidPayload{Reason: "configuration changed"}}
	compact := CommitInput{Payload: domain.ContinuationACPPayload{ProviderID: llm.NewProviderID(), ExternalSessionID: "external"}}
	resume := CommitInput{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}
	initial := settings
	initial.SourceEventID = "settings:first"
	message := CommitInput{SourceEventID: "first", Payload: domain.UserMessagePayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}},
	}}
	st := New()
	control := st.WithControl(source)
	for _, tc := range []struct {
		name   string
		store  *Store
		inputs []CommitInput
		want   []string
	}{
		{"idle ACP compaction", control, []CommitInput{compact}, []string{source}},
		{"settings only", control, []CommitInput{settings}, []string{source}},
		{"invalidate continuation", control, []CommitInput{settings, invalid}, []string{source, source + ":1"}},
		{"resume", control, []CommitInput{settings, resume}, []string{source, source + ":1"}},
		{"invalidation alone", control, []CommitInput{invalid}, []string{""}},
		{"initial settings", st, []CommitInput{settings}, []string{""}},
		{"initial message", control, []CommitInput{initial, message}, []string{"settings:first", "first"}},
	} {
		batch, err := encodeCommitInputs(tc.store.controlInputs(tc.inputs))
		if err != nil || !slices.Equal(batch.sourceEventIDs, tc.want) {
			t.Errorf("%s: source IDs = %q, %v; want %q", tc.name, batch.sourceEventIDs, err, tc.want)
		}
	}
}

func TestWrapStoreErrPreservesContextCancellation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	if err := wrapStoreErr(ctx, context.Canceled, "op"); !errors.Is(err, context.Canceled) {
		t.Fatalf("wrapStoreErr(Canceled) = %v, want context.Canceled", err)
	}
	if err := wrapStoreErr(ctx, context.DeadlineExceeded, "op"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wrapStoreErr(DeadlineExceeded) = %v, want context.DeadlineExceeded", err)
	}
	pgCanceled := &pgconn.PgError{Code: pgerrcode.QueryCanceled}
	if err := wrapStoreErr(canceled, pgCanceled, "op"); !errors.Is(err, context.Canceled) {
		t.Fatalf("wrapStoreErr(canceled, QueryCanceled) = %v, want context.Canceled", err)
	}
	ordinary := errors.New("boom")
	wrapped := wrapStoreErr(ctx, ordinary, "op failed")
	if ae, ok := errors.AsType[*apperr.Error](wrapped); !ok || ae.Code != public.CodeStoreFailed || !errors.Is(wrapped, ordinary) {
		t.Fatalf("wrapStoreErr(ordinary) = %v, want CodeStoreFailed wrapping ordinary", wrapped)
	}
}

func TestCompletionRestartSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		payload domain.CommitPayload
		restart bool
	}{
		{domain.ExecutionUpdatedPayload{}, true},
		{domain.SchedulePayload{}, true},
		{domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}, true},
		{domain.ResumePayload{Reason: domain.ResumeReasonRecovery}, false},
		{domain.DynamicEventObservedPayload{}, false},
		{domain.AwaitTimedOutPayload{}, false},
		{domain.ContinuationACPPayload{}, false},
	} {
		batch := []domain.CommitRecord{{CommitType: tc.payload.CommitType(), Payload: tc.payload}}
		checkPrior := batchMayTransitionCompletion([]domain.CommitPayload{tc.payload})
		terminal, restart, _ := classifyBatchCompletionTransition(batch)
		if checkPrior != tc.restart || restart != tc.restart || terminal != nil {
			t.Errorf("%+v: check prior=%t restart=%t, want both %t without a result, got %+v", tc.payload, checkPrior, restart, tc.restart, terminal)
		}
	}
}
