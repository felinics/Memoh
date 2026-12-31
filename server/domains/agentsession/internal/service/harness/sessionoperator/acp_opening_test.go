package sessionoperator

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (m *managedTerminal) consumeOpening(msg string) {
	m.t.Helper()
	ctx := m.t.Context()
	key := store.TurnKey{TenantID: m.tenant, SessionID: m.sessionID(op.OpeningConversationID(msg).String())}
	lease, ok, err := m.svc.turns.Acquire(ctx, key)
	if err != nil || !ok {
		m.t.Fatalf("acquire opening: %t, %v", ok, err)
	}
	if _, err = m.svc.turns.AckAndInspect(ctx, lease, queuedClient(m.t, m.svc.turns, lease, msg), -1); err != nil {
		m.t.Fatal(err)
	}
	more, err := m.svc.turns.Finish(ctx, lease, store.TurnControl{MessageID: msg}, store.TurnResult{Clock: 1})
	if err != nil || more {
		m.t.Fatalf("finish opening: more=%t, %v", more, err)
	}
}

func (m *managedTerminal) deleteOpeningProvider(ctx context.Context, id llm.ProviderID) {
	m.t.Helper()
	if err := db.WithinTenantActorTx(ctx, m.svc.pool, m.tenant, m.member, nil, func(txCtx context.Context, tx db.Tx) error {
		deleted, delErr := m.svc.store.DeleteProvider(txCtx, tx, m.tenant, id)
		if delErr == nil && !deleted {
			return errors.New("provider was not deleted")
		}
		return delErr
	}); err != nil {
		m.t.Fatal(err)
	}
}

func TestACPOpeningProofUsesResolvedProtocol(t *testing.T) {
	t.Parallel()
	for _, rec := range []store.ProviderRecord{httpProvider(), acpProvider(t, workspace.NewWorkspaceID())} {
		view := store.ProviderView{
			ID: rec.ID, Protocol: rec.Protocol, ConfigJSON: rec.ConfigJSON, ModelsJSON: rec.ModelsJSON, Enabled: true,
		}
		input := &op.InputCommand{ProviderID: rec.ID, Text: "start"}
		cmd, err := newSubmission(uuid.NewV7().String(), 0, input)
		if err != nil {
			t.Fatal(err)
		}
		original := cmd.control.Intent
		if err = new(Operator).prepareFirstFromView(view, uuid.NewV7(), uuid.NewV7(), &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.validatedACP != (rec.Protocol == llm.ProtocolACP) || cmd.control.Intent != original {
			t.Fatalf("incorrect protocol evidence or changed retry identity for %s", rec.Protocol)
		}
	}
}

func TestACPOpeningReceiptAfterProviderDeletion(t *testing.T) {
	t.Parallel()
	for _, selector := range []string{"--acp-client", "--provider"} {
		t.Run(selector, func(t *testing.T) {
			m := newManagedTerminal(t)
			acp := m.save(m.tenant, m.member, acpProvider(t, m.home))
			customerMsg := uuid.NewV7().String()
			ctx := customerContext(t.Context(), m.tenant, m.member)
			req := op.Submission{
				TenantID: m.tenant, ActorID: m.member, MessageID: customerMsg, ConversationID: op.OpeningConversationID(customerMsg).String(),
				Action: &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: selector == "--acp-client"},
			}
			first, err := m.svc.SubmitControl(ctx, req)
			if err != nil || first.MessageID != customerMsg {
				t.Fatalf("customer opening: %+v, %v", first, err)
			}
			m.requireChecks("opening", "customer:"+m.home.String())

			m.consumeOpening(customerMsg)
			m.deleteOpeningProvider(ctx, acp.ID)

			before := m.wakes
			for _, flag := range []string{"--acp-client", "--provider"} {
				req.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: flag == "--acp-client"}
				if replay, retryErr := m.svc.SubmitControl(ctx, req); retryErr != nil || replay != first {
					t.Fatalf("customer %s: %+v, %v", flag, replay, retryErr)
				}
			}
			req.Action = &op.InputCommand{ProviderID: acp.ID, Text: "different", RequireACP: true}
			_, err = m.svc.SubmitControl(ctx, req)
			_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
			req.MessageID = uuid.NewV7().String()
			req.ConversationID = op.OpeningConversationID(req.MessageID).String()
			_, err = m.svc.SubmitControl(ctx, req)
			_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
			if m.wakes != before {
				t.Fatal("consumed receipt woke the worker")
			}
			m.requireChecks("retries")
		})
	}
}

func TestACPOpeningLegacyReceipt(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	acp := m.save(m.tenant, m.member, acpProvider(t, m.home))
	ctx := customerContext(t.Context(), m.tenant, m.member)
	msg := uuid.NewV7().String()
	conv := op.OpeningConversationID(msg)
	key := store.TurnKey{TenantID: m.tenant, SessionID: m.sessionID(conv.String())}
	input := &op.InputCommand{ProviderID: acp.ID, Text: "start"}
	cmd, err := newSubmission(msg, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	cmd.openingActor = m.member
	if err = m.svc.admitCreating(ctx, key, conv, &cmd); err != nil {
		t.Fatal(err)
	}
	// Older writers admitted the same payload without the protocol tag.
	if _, err = m.svc.turns.AdmitControl(ctx, key, "", cmd.control); err != nil {
		t.Fatal(err)
	}
	m.consumeOpening(msg)
	req := op.Submission{TenantID: m.tenant, ActorID: m.member, MessageID: msg, ConversationID: conv.String(), Action: input}
	input.RequireACP = true
	first, err := m.svc.SubmitControl(ctx, req)
	if err != nil || first.MessageID != msg {
		t.Fatalf("legacy private ACP receipt: %+v, %v", first, err)
	}
	m.deleteOpeningProvider(ctx, acp.ID)
	got, err := m.svc.SubmitControl(ctx, req)
	_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
	if got != (op.Admission{}) {
		t.Fatalf("unverified receipt: %+v", got)
	}
	input.RequireACP = false
	if replay, replayErr := m.svc.SubmitControl(ctx, req); replayErr != nil || replay != first || m.wakes != 0 {
		t.Fatalf("legacy provider retry: %+v, %v, wakes=%d", replay, replayErr, m.wakes)
	}
}

func TestACPOpeningConcurrentReplay(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	acp := m.save(m.tenant, m.member, acpProvider(t, m.home))
	msg := uuid.NewV7().String()
	conv := op.OpeningConversationID(msg)
	ctx := customerContext(t.Context(), m.tenant, m.member)
	key := store.TurnKey{TenantID: m.tenant, SessionID: m.sessionID(conv.String())}
	input := &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: true}
	loser, err := newSubmission(msg, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	loser.openingActor = m.member
	if stale, checkErr := m.svc.checkACPOpening(ctx, key, loser.control); !errors.Is(checkErr, store.ErrTurnConflict) || stale.Admitted {
		t.Fatalf("missing second lookup cleared the conflict: %+v, %v", stale, checkErr)
	}

	// Pause the strict selector immediately before CAS. Let the generic
	// selector win and finish, then exercise both reconciliation paths.
	if err = m.svc.admitCreating(ctx, key, conv, &loser); err != nil {
		t.Fatal(err)
	}
	if _, err = m.svc.SubmitControl(ctx, op.Submission{
		TenantID: m.tenant, ActorID: m.member, ConversationID: conv.String(), MessageID: msg,
		Action: &op.InputCommand{ProviderID: acp.ID, Text: input.Text},
	}); err != nil {
		t.Fatal(err)
	}
	acp.Enabled = false
	if err = db.WithinTenantActorTx(ctx, m.svc.pool, m.tenant, m.member, nil, func(txCtx context.Context, tx db.Tx) error {
		_, updateErr := m.svc.store.UpdateProvider(txCtx, tx, acp)
		return updateErr
	}); err != nil {
		t.Fatal(err)
	}
	if state, checkErr := m.svc.checkAdmission(ctx, key, loser); checkErr != nil || !state.Admitted || state.Consumed {
		t.Fatalf("pending ACP receipt after disabling the provider: %+v, %v", state, checkErr)
	}
	m.consumeOpening(msg)
	for _, readErr := range []error{nil, store.ErrTurnConflict} {
		if wake, finishErr := m.svc.finishAdmission(ctx, key, "", loser, readErr); finishErr != nil || wake {
			t.Fatalf("concurrent replay: wake=%t, %v", wake, finishErr)
		}
	}
}
