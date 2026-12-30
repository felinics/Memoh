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
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func customerContext(ctx context.Context, tenant, actor uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		TenantID: tenant, ActorID: actor, Permissions: []authctx.Permission{public.PermChatUse},
	})
}

func patContext(ctx context.Context, tenant, actor uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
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
	staff, staffPAT, machineTool, customerKey, machineUnknown, denied, suspended := customer, customer, customer, customer, customer, customer, customer
	staff.Plane, staff.CredentialKind = authctx.PlaneStaff, authctx.CredentialStaffSession
	staffPAT.Plane, staffPAT.CredentialKind = authctx.PlaneStaff, authctx.CredentialStaffPAT
	machineTool.Plane, machineTool.CredentialKind = authctx.PlaneMachine, authctx.CredentialMachine
	customerKey.CredentialKind = authctx.CredentialTenantAPIKey
	machineUnknown.Plane, machineUnknown.CredentialKind = authctx.PlaneMachine, ""
	denied.Permissions = []authctx.Permission{public.PermProvidersRead}
	suspended.TenantSuspended = true
	suspended.Permissions = []authctx.Permission{public.PermProvidersRead}
	patDenied := authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
		TenantID: tenant, ActorID: actor, Permissions: []authctx.Permission{public.PermProvidersRead},
	}
	keyDenied := authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialTenantAPIKey,
		TenantID: tenant, ActorID: actor, Permissions: []authctx.Permission{public.PermProvidersRead},
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		code string
	}{
		{"anonymous", t.Context(), authctx.CodeUnauthenticated},
		{"staff", authctx.WithContext(t.Context(), staff), authctx.CodeWrongPlane},
		{"staff pat", authctx.WithContext(t.Context(), staffPAT), authctx.CodeWrongPlane},
		{"resource-bound machine credential", authctx.WithContext(t.Context(), machineTool), authctx.CodeForbidden},
		{"not a customer session", authctx.WithContext(t.Context(), customerKey), authctx.CodeForbidden},
		{"machine without credential kind", authctx.WithContext(t.Context(), machineUnknown), authctx.CodeForbidden},
		{"no chat permission", authctx.WithContext(t.Context(), denied), authctx.CodeForbidden},
		{"pat without chat permission", authctx.WithContext(t.Context(), patDenied), authctx.CodeForbidden},
		{"tenant api key without chat permission", authctx.WithContext(t.Context(), keyDenied), authctx.CodeForbidden},
		{"suspended tenant without chat permission", authctx.WithContext(t.Context(), suspended), authctx.CodeTenantSuspended},
		{"missing actor", customerContext(t.Context(), tenant, uuid.Nil()), authctx.CodeForbidden},
		{"pat missing actor", patContext(t.Context(), tenant, uuid.Nil()), authctx.CodeForbidden},
		{"missing tenant", customerContext(t.Context(), uuid.Nil(), actor), authctx.CodeTenantRequired},
		{"pat missing tenant", patContext(t.Context(), uuid.Nil(), actor), authctx.CodeTenantRequired},
		{"other tenant", customerContext(t.Context(), uuid.NewV7(), actor), authctx.CodeForbidden},
		{"pat other tenant", patContext(t.Context(), uuid.NewV7(), actor), authctx.CodeForbidden},
		{"other actor", customerContext(t.Context(), tenant, uuid.NewV7()), authctx.CodeForbidden},
		{"pat other actor", patContext(t.Context(), tenant, uuid.NewV7()), authctx.CodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := apperr.KindPermissionDenied
			if tc.code == authctx.CodeUnauthenticated {
				kind = apperr.KindUnauthenticated
			}
			check := func(err error) {
				t.Helper()
				_ = apperrtest.RequireError(t, err, kind, tc.code)
			}
			for _, action := range []op.Command{
				&op.InputCommand{Text: "hello"},
				&op.AnswerCommand{},
				&op.CreateAskCommand{},
				&op.ProgressCommand{Text: "note"},
				&op.ResumeCommand{},
				&op.CompactCommand{Resume: new(true)},
				&op.CompactCommand{Resume: new(false)},
				&op.ConfigCommand{Model: "m", Resume: new(true)},
				&op.ConfigCommand{Model: "m", Resume: new(false)},
				(*op.ConfigCommand)(nil),
			} {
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
			_, err = svc.WatchTurn(tc.ctx, tenant, actor, conversation, message, "", func(op.Event) error { return nil })
			check(err)
			check(svc.StopTurn(tc.ctx, tenant, actor, conversation, message, nil))
			check(svc.StopTurn(tc.ctx, tenant, actor, conversation, message, new("explicit failure")))
			check(svc.StopTurnTarget(tc.ctx, tenant, actor, conversation, op.TurnTarget{TurnClock: 1}, nil))
			_, err = svc.GetConversation(tc.ctx, tenant, actor, op.ConversationRequest{ConversationID: conversation})
			check(err)
			_, err = svc.GetChatWork(tc.ctx, tenant, actor, op.WorkRequest{ConversationID: conversation})
			check(err)
			pos := &public.CommitPos{CommitIndex: 1}
			_, err = svc.GetChatWork(tc.ctx, tenant, actor, op.WorkRequest{ConversationID: conversation, First: pos, Last: pos})
			check(err)
			_, err = svc.Observer(tc.ctx, tenant, actor)
			check(err)
			_, err = o.ListConversations(tc.ctx, 1, "")
			check(err)
			check(o.Observe(tc.ctx, conversation, nil))
			check(o.Observe(tc.ctx, conversation, func(op.Observation) error { return nil }))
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

func TestCustomerSessionReachesStorageAndCoordination(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation, message := uuid.NewV7().String(), uuid.NewV7().String()
	pool := dbtest.NewFakeTransactor()
	pool.InjectError = errors.New("reached storage past auth")
	kr, err := crypto.NewKeyring("v1", []byte("test-cursor-sealer-key-32-bytes!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		t.Fatal(err)
	}
	var svc op.Service = New(pool, store.New(), nil, nil, nil).WithCursorSealer(sealer)
	pos := &public.CommitPos{CommitIndex: 1}

	tenantKeyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialTenantAPIKey,
		TenantID: tenant, ActorID: actor, Permissions: []authctx.Permission{public.PermChatUse},
	})
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"session", customerContext(t.Context(), tenant, actor)},
		{"pat", patContext(t.Context(), tenant, actor)},
		{"tenant_api_key", tenantKeyCtx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			o, err := svc.Observer(ctx, tenant, actor)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = o.ListConversations(ctx, 1, ""); !errors.Is(err, pool.InjectError) {
				t.Fatalf("ListConversations: %v", err)
			}
			if _, err = o.State(ctx, conversation); !errors.Is(err, pool.InjectError) {
				t.Fatalf("State: %v", err)
			}
			if _, err = o.Index(ctx, conversation, nil, nil, 1); !errors.Is(err, pool.InjectError) {
				t.Fatalf("Index: %v", err)
			}
			q := op.HistoryRange{ConversationID: conversation}
			if _, err = o.History(ctx, q, false, 1); !errors.Is(err, pool.InjectError) {
				t.Fatalf("History: %v", err)
			}
			if _, _, err = o.Count(ctx, q); !errors.Is(err, pool.InjectError) {
				t.Fatalf("Count: %v", err)
			}
			if _, _, err = o.Usage(ctx, q); !errors.Is(err, pool.InjectError) {
				t.Fatalf("Usage: %v", err)
			}
			if _, err = svc.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conversation}); !errors.Is(err, pool.InjectError) {
				t.Fatalf("GetConversation: %v", err)
			}
			if _, err = svc.GetChatWork(ctx, tenant, actor, op.WorkRequest{ConversationID: conversation, First: pos, Last: pos}); !errors.Is(err, pool.InjectError) {
				t.Fatalf("GetChatWork: %v", err)
			}

			for _, action := range []op.Command{
				&op.InputCommand{Text: "hello"},
				&op.ProgressCommand{Text: "progress"},
				&op.ResumeCommand{},
				&op.CompactCommand{Resume: new(true)},
				&op.CompactCommand{Resume: new(false)},
				&op.ConfigCommand{Model: "m", Resume: new(true)},
				&op.ConfigCommand{Model: "m", Resume: new(false)},
				&op.AnswerCommand{},
				&op.CreateAskCommand{},
			} {
				_, err = svc.SubmitControl(ctx, op.Submission{
					TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: message, ExpectedTurnClock: 1, Action: action,
				})
				_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
			}
			err = o.Observe(ctx, conversation, func(op.Observation) error { return nil })
			_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
			_, err = svc.WatchTurn(ctx, tenant, actor, conversation, message, "", func(op.Event) error { return nil })
			_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
			_ = apperrtest.RequireCode(t, svc.StopTurn(ctx, tenant, actor, conversation, message, nil), public.CodeStoreFailed)
			_ = apperrtest.RequireCode(t, svc.StopTurn(ctx, tenant, actor, conversation, message, new("explicit failure")), public.CodeStoreFailed)
			_ = apperrtest.RequireCode(t, svc.StopTurnTarget(ctx, tenant, actor, conversation, op.TurnTarget{TurnClock: 1}, nil), public.CodeStoreFailed)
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
		{1, (*op.CreateAskCommand)(nil), "action", apperr.ViolationRequired},
		{1, &op.CreateAskCommand{}, "questions", apperr.ViolationInvalidFormat},
		{1, (*op.AnswerCommand)(nil), "answers", apperr.ViolationInvalidFormat},
		{1, &op.AnswerCommand{AskID: 1}, "answers", apperr.ViolationInvalidFormat},
		{0, &op.AnswerCommand{AskID: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {Skipped: true}}}}, "answers", apperr.ViolationInvalidFormat},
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
	rows := []store.OwnedConversation{{ID: id, ConversationID: conversation, TurnClock: 1, TurnOpen: true}}
	owner := observer{tenant: tenant, actor: actor}
	items, err := owner.summaries(ctx, dbtest.FakeReader(), rows, false, false)
	if err != nil || len(items) != 1 || items[0].ConversationID != conversation.String() || items[0].TurnClock != 1 || !items[0].TurnOpen || items[0].Preview != "" {
		t.Fatalf("directory without previews: %+v, %v", items, err)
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
		_, err = o.summaries(other, dbtest.FakeReader(), rows, true, false)
		_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
		_, err = o.summaries(other, dbtest.FakeReader(), rows, false, false)
		_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	}
}
