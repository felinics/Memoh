package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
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

// admitLegacyOpening stores an untagged opening receipt encoded with the
// legacy raw json.Marshal(input) intent independently of newSubmission.
func (m *managedTerminal) admitLegacyOpening(ctx context.Context, msg string, input *op.InputCommand) (store.TurnKey, uuid.UUID) {
	m.t.Helper()
	conv := op.OpeningConversationID(msg)
	key := store.TurnKey{TenantID: m.tenant, SessionID: m.sessionID(conv.String())}
	rawIntent, err := json.Marshal(input)
	if err != nil {
		m.t.Fatal(err)
	}
	if _, err = m.svc.turns.AdmitControl(ctx, key, "", store.TurnControl{
		MessageID: msg,
		Payload:   "{}",
		Intent:    string(rawIntent),
	}); err != nil {
		m.t.Fatal(err)
	}
	return key, conv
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
	t.Run("exact raw retry and whitespace mismatch conflict", func(t *testing.T) {
		m := newManagedTerminal(t)
		acp := m.save(m.tenant, m.member, acpProvider(t, m.home))
		ctx := customerContext(t.Context(), m.tenant, m.member)

		// Row 1: legacy untagged receipt with padded key/value.
		paddedMsg := uuid.NewV7().String()
		_, paddedConv := m.admitLegacyOpening(ctx, paddedMsg, &op.InputCommand{
			ProviderID:         acp.ID,
			Text:               "start",
			ACPConfigOverrides: map[string]string{" mode ": " plan "},
		})
		paddedReq := op.Submission{
			TenantID: m.tenant, ActorID: m.member, MessageID: paddedMsg, ConversationID: paddedConv.String(),
		}
		// While pending, exact retries under both selectors succeed and repair wakeup.
		paddedReq.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{" mode ": " plan "}}
		first, err := m.svc.SubmitControl(ctx, paddedReq)
		if err != nil || first.MessageID != paddedMsg || m.wakes != 1 {
			t.Fatalf("pending legacy exact strict retry: %+v, %v, wakes=%d", first, err, m.wakes)
		}
		paddedReq.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{" mode ": " plan "}}
		if replay, retryErr := m.svc.SubmitControl(ctx, paddedReq); retryErr != nil || replay != first || m.wakes != 2 {
			t.Fatalf("pending legacy exact plain retry: %+v, %v, wakes=%d", replay, retryErr, m.wakes)
		}
		m.consumeOpening(paddedMsg)
		wakesBefore := m.wakes
		for _, requireACP := range []bool{true, false} {
			paddedReq.Action = &op.InputCommand{
				ProviderID: acp.ID, Text: "start", RequireACP: requireACP,
				ACPConfigOverrides: map[string]string{" mode ": " plan "},
			}
			if replay, retryErr := m.svc.SubmitControl(ctx, paddedReq); retryErr != nil || replay != first || m.wakes != wakesBefore {
				t.Fatalf("consumed legacy exact retry (requireACP=%t): %+v, %v, wakes=%d", requireACP, replay, retryErr, m.wakes)
			}
		}
		// Reverse whitespace difference, changed text, and changed override value must conflict.
		for _, action := range []*op.InputCommand{
			{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{"mode": "plan"}},
			{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"mode": "plan"}},
			{ProviderID: acp.ID, Text: "changed", ACPConfigOverrides: map[string]string{" mode ": " plan "}},
			{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{" mode ": " edit "}},
		} {
			paddedReq.Action = action
			got, conflictErr := m.svc.SubmitControl(ctx, paddedReq)
			_ = apperrtest.RequireCode(t, conflictErr, public.CodeClockConflict)
			if got != (op.Admission{}) || m.wakes != wakesBefore {
				t.Fatalf("mismatched input claimed legacy padded receipt: %+v, wakes=%d", got, m.wakes)
			}
		}

		// Row 2: legacy untagged receipt with trimmed key/value must NOT be claimed by padded input.
		trimmedMsg := uuid.NewV7().String()
		_, trimmedConv := m.admitLegacyOpening(ctx, trimmedMsg, &op.InputCommand{
			ProviderID:         acp.ID,
			Text:               "start",
			ACPConfigOverrides: map[string]string{"mode": "plan"},
		})
		m.consumeOpening(trimmedMsg)
		trimmedReq := op.Submission{
			TenantID: m.tenant, ActorID: m.member, MessageID: trimmedMsg, ConversationID: trimmedConv.String(),
		}
		for _, action := range []*op.InputCommand{
			{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{" mode ": " plan "}},
			{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{" mode ": " plan "}},
			{ProviderID: acp.ID, Text: "changed", ACPConfigOverrides: map[string]string{"mode": "plan"}},
			{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{"mode": "edit"}},
		} {
			trimmedReq.Action = action
			got, conflictErr := m.svc.SubmitControl(ctx, trimmedReq)
			_ = apperrtest.RequireCode(t, conflictErr, public.CodeClockConflict)
			if got != (op.Admission{}) || m.wakes != wakesBefore {
				t.Fatalf("mismatched input claimed legacy trimmed receipt: %+v, wakes=%d", got, m.wakes)
			}
		}
		trimmedReq.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"mode": "plan"}}
		if replay, retryErr := m.svc.SubmitControl(ctx, trimmedReq); retryErr != nil || replay.MessageID != trimmedMsg || m.wakes != wakesBefore {
			t.Fatalf("exact legacy trimmed retry: %+v, %v, wakes=%d", replay, retryErr, m.wakes)
		}

		// After provider deletion, strict selector rejects the untagged receipt while plain selector still replays.
		m.deleteOpeningProvider(ctx, acp.ID)
		paddedReq.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{" mode ": " plan "}}
		got, err := m.svc.SubmitControl(ctx, paddedReq)
		_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
		if got != (op.Admission{}) {
			t.Fatalf("deleted provider passed strict legacy check: %+v", got)
		}
		paddedReq.Action = &op.InputCommand{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{" mode ": " plan "}}
		if replay, replayErr := m.svc.SubmitControl(ctx, paddedReq); replayErr != nil || replay != first || m.wakes != wakesBefore {
			t.Fatalf("plain selector failed deleted legacy replay: %+v, %v, wakes=%d", replay, replayErr, m.wakes)
		}
	})

	t.Run("strict selector rejects non-ACP and invisible providers on legacy hit", func(t *testing.T) {
		m := newManagedTerminal(t)
		http := m.save(m.tenant, m.member, httpProvider())
		foreignACP := m.save(m.tenant, uuid.NewV7(), acpProvider(t, m.home))
		ctx := customerContext(t.Context(), m.tenant, m.member)

		for _, tc := range []struct {
			name     string
			provider llm.ProviderID
			wantCode string
		}{
			{name: "non-ACP provider with overrides", provider: http.ID, wantCode: public.CodeInvalidInput},
			{name: "invisible member ACP provider", provider: foreignACP.ID, wantCode: llm.CodeProviderNotFound},
		} {
			msg := uuid.NewV7().String()
			_, conv := m.admitLegacyOpening(ctx, msg, &op.InputCommand{
				ProviderID:         tc.provider,
				Text:               "start",
				ACPConfigOverrides: map[string]string{" mode ": " plan "},
			})
			m.consumeOpening(msg)
			req := op.Submission{
				TenantID: m.tenant, ActorID: m.member, MessageID: msg, ConversationID: conv.String(),
				Action: &op.InputCommand{
					ProviderID: tc.provider, Text: "start", RequireACP: true,
					ACPConfigOverrides: map[string]string{" mode ": " plan "},
				},
			}
			got, err := m.svc.SubmitControl(ctx, req)
			_ = apperrtest.RequireCode(t, err, tc.wantCode)
			if got != (op.Admission{}) || m.wakes != 0 {
				t.Fatalf("%s: strict selector accepted untagged receipt: %+v, wakes=%d", tc.name, got, m.wakes)
			}
			req.Action = &op.InputCommand{
				ProviderID: tc.provider, Text: "start",
				ACPConfigOverrides: map[string]string{" mode ": " plan "},
			}
			if replay, plainErr := m.svc.SubmitControl(ctx, req); plainErr != nil || replay.MessageID != msg || m.wakes != 0 {
				t.Fatalf("%s: plain selector exact retry failed: %+v, %v, wakes=%d", tc.name, replay, plainErr, m.wakes)
			}
		}
	})
}

func TestACPOpeningTaggedNormalizedReplay(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	acp := m.save(m.tenant, m.member, acpProvider(t, m.home))
	ctx := customerContext(t.Context(), m.tenant, m.member)
	msg := uuid.NewV7().String()
	conv := op.OpeningConversationID(msg)
	req := op.Submission{
		TenantID: m.tenant, ActorID: m.member, MessageID: msg, ConversationID: conv.String(),
		Action: &op.InputCommand{
			ProviderID: acp.ID, Text: "start", RequireACP: true,
			ACPConfigOverrides: map[string]string{" mode ": " plan ", " thought_level ": " high "},
		},
	}
	first, err := m.svc.SubmitControl(ctx, req)
	if err != nil || first.MessageID != msg || m.wakes != 1 {
		t.Fatalf("initial tagged ACP opening: %+v, %v, wakes=%d", first, err, m.wakes)
	}
	// While pending, whitespace/key-order variants across both selectors replay and repair wakeup.
	for _, action := range []*op.InputCommand{
		{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{"thought_level": "high", "mode": "plan"}},
		{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"thought_level": " high ", "mode": "plan"}},
	} {
		before := m.wakes
		req.Action = action
		if replay, retryErr := m.svc.SubmitControl(ctx, req); retryErr != nil || replay != first || m.wakes != before+1 {
			t.Fatalf("pending normalized replay: %+v, %v, wakes=%d", replay, retryErr, m.wakes)
		}
	}
	wakesBefore := m.wakes
	for _, action := range []*op.InputCommand{
		{ProviderID: acp.ID, Text: "different", RequireACP: true, ACPConfigOverrides: map[string]string{"mode": "plan", "thought_level": "high"}},
		{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"mode": "edit", "thought_level": "high"}},
		{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{"mode": "plan"}},
	} {
		req.Action = action
		got, conflictErr := m.svc.SubmitControl(ctx, req)
		_ = apperrtest.RequireCode(t, conflictErr, public.CodeClockConflict)
		if got != (op.Admission{}) || m.wakes != wakesBefore {
			t.Fatalf("different valid input admitted on tagged receipt: %+v, wakes=%d", got, m.wakes)
		}
	}
	m.consumeOpening(msg)
	m.deleteOpeningProvider(ctx, acp.ID)
	for _, action := range []*op.InputCommand{
		{ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"thought_level": "high", "mode": "plan"}},
		{ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{" mode ": " plan ", " thought_level ": " high "}},
	} {
		req.Action = action
		if replay, retryErr := m.svc.SubmitControl(ctx, req); retryErr != nil || replay != first || m.wakes != wakesBefore {
			t.Fatalf("consumed normalized replay after deletion: %+v, %v, wakes=%d", replay, retryErr, m.wakes)
		}
	}
	// Managed wrappers must keep their own identity and never initialize legacyInputIntent.
	caller := op.ManagedAskCaller{TenantID: m.tenant, ActorID: m.member, ExecutionID: workspace.NewExecutionID().String()}
	managed, err := managedSubmission(caller, op.ManagedRequest{
		Path: managedSpawn, MessageID: uuid.NewV7().String(), Message: "start",
		ACPClient: acp.ID.String(), ACPConfigOverrides: map[string]string{" mode ": " plan "},
	}, nil, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	if managed.legacyInputIntent != "" || !strings.HasPrefix(managed.control.Intent, "tool:"+caller.ExecutionID+":7:") {
		t.Fatalf("managed spawn intent corrupted: legacy=%q, intent=%q", managed.legacyInputIntent, managed.control.Intent)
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
	input := &op.InputCommand{
		ProviderID: acp.ID, Text: "start", RequireACP: true,
		ACPConfigOverrides: map[string]string{" mode ": " plan ", " thought_level ": " high "},
	}
	loser, err := newSubmission(msg, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	if err = setLegacyOpeningIntent(&loser); err != nil {
		t.Fatal(err)
	}
	loser.openingActor = m.member
	if stale, checkErr := m.svc.checkACPOpening(ctx, key, loser.control); !errors.Is(checkErr, store.ErrTurnConflict) || stale.Admitted {
		t.Fatalf("missing second lookup cleared the conflict: %+v, %v", stale, checkErr)
	}

	// Pause the strict selector immediately before CAS. Let the generic
	// selector win with normalized overrides, then exercise both reconciliation paths.
	if err = m.svc.admitCreating(ctx, key, conv, &loser); err != nil {
		t.Fatal(err)
	}
	if _, err = m.svc.SubmitControl(ctx, op.Submission{
		TenantID: m.tenant, ActorID: m.member, ConversationID: conv.String(), MessageID: msg,
		Action: &op.InputCommand{
			ProviderID: acp.ID, Text: input.Text,
			ACPConfigOverrides: map[string]string{"thought_level": "high", "mode": "plan"},
		},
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
	for _, readErr := range []error{nil, store.ErrTurnConflict} {
		if wake, finishErr := m.svc.finishAdmission(ctx, key, "", loser, readErr); finishErr != nil || !wake {
			t.Fatalf("pending concurrent CAS recheck (%v): wake=%t, %v", readErr, wake, finishErr)
		}
	}
	m.consumeOpening(msg)
	for _, readErr := range []error{nil, store.ErrTurnConflict} {
		if wake, finishErr := m.svc.finishAdmission(ctx, key, "", loser, readErr); finishErr != nil || wake {
			t.Fatalf("concurrent replay: wake=%t, %v", wake, finishErr)
		}
	}

	// Concurrent CAS recheck against a legacy untagged receipt must preserve raw exact matching.
	legacyMsg := uuid.NewV7().String()
	legacyKey, _ := m.admitLegacyOpening(ctx, legacyMsg, &op.InputCommand{
		ProviderID: acp.ID, Text: "start", ACPConfigOverrides: map[string]string{"mode": "plan"},
	})
	m.consumeOpening(legacyMsg)
	mismatched, err := newSubmission(legacyMsg, 0, &op.InputCommand{
		ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{" mode ": " plan "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = setLegacyOpeningIntent(&mismatched); err != nil {
		t.Fatal(err)
	}
	mismatched.openingActor, mismatched.validatedACP = m.member, true
	for _, readErr := range []error{nil, store.ErrTurnConflict} {
		if wake, finishErr := m.svc.finishAdmission(ctx, legacyKey, "", mismatched, readErr); !errors.Is(finishErr, store.ErrTurnConflict) || wake {
			t.Fatalf("mismatched concurrent recheck (%v) claimed legacy receipt: wake=%t, %v", readErr, wake, finishErr)
		}
	}
	exact, err := newSubmission(legacyMsg, 0, &op.InputCommand{
		ProviderID: acp.ID, Text: "start", RequireACP: true, ACPConfigOverrides: map[string]string{"mode": "plan"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = setLegacyOpeningIntent(&exact); err != nil {
		t.Fatal(err)
	}
	exact.openingActor, exact.validatedACP = m.member, true
	for _, readErr := range []error{nil, store.ErrTurnConflict} {
		if wake, finishErr := m.svc.finishAdmission(ctx, legacyKey, "", exact, readErr); finishErr != nil || wake {
			t.Fatalf("exact concurrent recheck (%v) against legacy receipt: wake=%t, %v", readErr, wake, finishErr)
		}
	}
}
