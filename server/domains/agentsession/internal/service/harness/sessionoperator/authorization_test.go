package sessionoperator

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func customerContext(ctx context.Context, tenant, actor uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		TenantID: tenant, ActorID: actor, Permissions: []authctx.Permission{public.PermChatUse},
	})
}

func TestDirectCallsRequireCurrentCustomer(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation, message := uuid.NewV7().String(), uuid.NewV7().String()
	var svc op.Service = New(nil, store.New(), nil, nil, nil)
	ctx := customerContext(t.Context(), tenant, actor)
	// An observer is a scoped handle, not a transferable authorization grant.
	o, err := svc.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	customer, _ := authctx.FromContext(ctx)
	machine, staff, key, denied := customer, customer, customer, customer
	machine.Plane, machine.CredentialKind = authctx.PlaneMachine, authctx.CredentialPAT
	staff.Plane, staff.CredentialKind = authctx.PlaneStaff, authctx.CredentialStaffSession
	key.CredentialKind = authctx.CredentialTenantAPIKey
	denied.Permissions = []authctx.Permission{public.PermProvidersRead}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		code string
	}{
		{"anonymous", t.Context(), authctx.CodeUnauthenticated},
		{"staff", authctx.WithContext(t.Context(), staff), authctx.CodeWrongPlane},
		{"machine", authctx.WithContext(t.Context(), machine), authctx.CodeCustomerOnly},
		{"not a customer session", authctx.WithContext(t.Context(), key), authctx.CodeForbidden},
		{"no chat permission", authctx.WithContext(t.Context(), denied), authctx.CodeForbidden},
		{"missing actor", customerContext(t.Context(), tenant, uuid.Nil()), authctx.CodeForbidden},
		{"missing tenant", customerContext(t.Context(), uuid.Nil(), actor), authctx.CodeTenantRequired},
		{"other tenant", customerContext(t.Context(), uuid.NewV7(), actor), authctx.CodeForbidden},
		{"other actor", customerContext(t.Context(), tenant, uuid.NewV7()), authctx.CodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				_ = apperrtest.RequireCode(t, err, tc.code)
			}
			for _, action := range []op.Command{&op.InputCommand{Text: "hello"}, &op.ResumeCommand{}, (*op.ConfigCommand)(nil)} {
				admission, err := svc.SubmitControl(tc.ctx, op.Submission{
					TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: message, ExpectedTurnClock: 1, Action: action,
				})
				check(err)
				if admission != (op.Admission{}) {
					t.Fatalf("unauthorized admission: %+v", admission)
				}
			}
			_, err := svc.WatchTurn(tc.ctx, tenant, actor, conversation, message, "", nil)
			check(err)
			check(svc.StopTurn(tc.ctx, tenant, actor, conversation, message, nil))
			_, err = svc.GetConversation(tc.ctx, tenant, actor, op.ConversationRequest{ConversationID: conversation})
			check(err)
			_, err = svc.GetChatWork(tc.ctx, tenant, actor, op.WorkRequest{ConversationID: conversation})
			check(err)
			_, err = svc.Observer(tc.ctx, tenant, actor)
			check(err)
			_, err = o.ListConversations(tc.ctx, 1, "")
			check(err)
			check(o.Observe(tc.ctx, conversation, nil))
			_, err = o.State(tc.ctx, conversation)
			check(err)
			_, err = o.Index(tc.ctx, conversation, nil, nil, 1)
			check(err)
			q := op.HistoryRange{ConversationID: conversation}
			_, err = o.History(tc.ctx, q, false, 1)
			check(err)
			_, _, err = o.Count(tc.ctx, q)
			check(err)
			_, _, err = o.Usage(tc.ctx, q)
			check(err)
		})
	}
}

func TestDirectCallsRequireEmitterOrCommandBeforeIO(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	conversation, message := uuid.NewV7().String(), uuid.NewV7().String()
	pool := dbtest.NewFakeTransactor()
	// No Redis client: invalid calls must fail before inspection or subscription.
	svc := New(pool, store.New(), &store.TurnStore{}, func(context.Context, domain.WakeupRequest) error {
		t.Fatal("unexpected wakeup")
		return nil
	}, nil)
	o, err := svc.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, err, "emit", apperr.ViolationRequired)
	}
	_, err = svc.WatchTurn(ctx, tenant, actor, conversation, message, "", nil)
	check(err)
	check(o.Observe(ctx, conversation, nil))
	req := op.Submission{TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: message}
	for _, tc := range []struct {
		clock            int64
		action           op.Command
		field, violation string
	}{
		{1, nil, "action", apperr.ViolationRequired},
		{1, (*op.InputCommand)(nil), "action", apperr.ViolationRequired},
		{1, (*op.ConfigCommand)(nil), "action", apperr.ViolationRequired},
		{1, (*op.CompactCommand)(nil), "action", apperr.ViolationRequired},
		{1, (*op.ResumeCommand)(nil), "action", apperr.ViolationRequired},
		{1, (*op.ProgressCommand)(nil), "action", apperr.ViolationRequired},
		{-1, &op.InputCommand{Text: "hello"}, "expected_turn_clock", apperr.ViolationMinValue},
		{-1, &op.ResumeCommand{}, "expected_turn_clock", apperr.ViolationMinValue},
		{0, &op.InputCommand{Text: "hello"}, "provider_id", apperr.ViolationInvalidFormat},
		{1, &op.InputCommand{Text: "  "}, "text", apperr.ViolationRequired},
		{1, &op.InputCommand{Text: "hello", Model: "other"}, "expected_turn_clock", apperr.ViolationConflict},
		{1, &op.ConfigCommand{}, "config", apperr.ViolationRequired},
		{1, &op.ProgressCommand{}, "text", apperr.ViolationRequired},
	} {
		req.ExpectedTurnClock, req.Action = tc.clock, tc.action
		admission, err := svc.SubmitControl(ctx, req)
		if admission != (op.Admission{}) {
			t.Fatalf("invalid %T received admission: %+v", tc.action, admission)
		}
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, err, tc.field, tc.violation)
	}
	if len(pool.ReadCalls) != 0 || len(pool.WriteCalls) != 0 {
		t.Fatal("unexpected storage access")
	}
}

func TestDirectReadsRequireStorage(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation := uuid.NewV7().String()
	pos := &public.CommitPos{CommitIndex: 1}
	for _, tc := range []struct {
		name string
		svc  op.Service
	}{
		{"offline", New(nil, store.New(), nil, nil, nil)},
		{"missing pool", New(nil, store.New(), &store.TurnStore{}, nil, nil)},
		{"missing store", New(dbtest.NewFakeTransactor(), nil, &store.TurnStore{}, nil, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := customerContext(t.Context(), tenant, actor)
			o, err := tc.svc.Observer(ctx, tenant, actor)
			if err != nil {
				t.Fatal(err)
			}
			check := func(err error) {
				t.Helper()
				_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
			}
			_, err = tc.svc.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conversation})
			check(err)
			_, err = tc.svc.GetChatWork(ctx, tenant, actor, op.WorkRequest{ConversationID: conversation, First: pos, Last: pos})
			check(err)
			_, err = o.ListConversations(ctx, 1, "")
			check(err)
			check(o.Observe(ctx, conversation, func(op.Observation) error {
				t.Fatal("unexpected observation")
				return nil
			}))
			_, err = o.State(ctx, conversation)
			check(err)
			_, err = o.Index(ctx, conversation, nil, nil, 1)
			check(err)
			q := op.HistoryRange{ConversationID: conversation}
			_, err = o.History(ctx, q, false, 1)
			check(err)
			_, _, err = o.Count(ctx, q)
			check(err)
			_, _, err = o.Usage(ctx, q)
			check(err)
		})
	}
}

func TestSnapshotReadsDoNotRequireCoordination(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	conversation := uuid.NewV7().String()
	pool := dbtest.NewFakeTransactor()
	pool.InjectError = errors.New("snapshot read reached storage")
	svc := New(pool, store.New(), nil, nil, nil)
	o, err := svc.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conversation})
	if !errors.Is(err, pool.InjectError) {
		t.Fatalf("GetConversation: %v", err)
	}
	if _, err = o.State(ctx, conversation); !errors.Is(err, pool.InjectError) {
		t.Fatalf("State: %v", err)
	}
}

func TestConversationOwnerScopesDirectoryAndQueue(t *testing.T) {
	t.Parallel()
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	id, err := authorizedSessionID(ctx, tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []observer{
		{tenant: tenant, actor: uuid.NewV7()},
		{tenant: uuid.NewV7(), actor: actor},
	} {
		other := customerContext(t.Context(), o.tenant, o.actor)
		otherID, err := authorizedSessionID(other, o.tenant, o.actor, conversation.String())
		if err != nil || otherID == id {
			t.Fatalf("same conversation UUID under a different principal: %v, %v", otherID, err)
		}
		_, err = o.summaries(other, dbtest.FakeReader(), []store.OwnedConversation{{ID: id, ConversationID: conversation}})
		_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	}
}
