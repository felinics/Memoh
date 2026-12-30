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
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

type fakeOpeningControlStore struct {
	checkFn func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error)
	admitFn func(context.Context, store.TurnKey, string, store.TurnControl) (bool, error)
	checks  int
	admits  int
}

func (f *fakeOpeningControlStore) CheckAdmission(ctx context.Context, key store.TurnKey, c store.TurnControl) (store.AdmissionState, error) {
	f.checks++
	return f.checkFn(ctx, key, c)
}

func (f *fakeOpeningControlStore) AdmitControl(ctx context.Context, key store.TurnKey, owner string, c store.TurnControl) (bool, error) {
	f.admits++
	return f.admitFn(ctx, key, owner, c)
}

func TestSubagentStartIntentDigestPreservesDistinctions(t *testing.T) {
	t.Parallel()
	empty := ""
	high := llm.ReasoningEffortHigh
	emptyEffort := llm.ReasoningEffort("")
	priority := llm.ServiceTierPriority
	emptyTier := llm.ServiceTier("")
	ws := "wrk_01jqq5keq0f00b72qj1z9ar44e"
	dir := "sub/dir"
	prov := llm.NewProviderID()
	conv := uuid.NewV7().String()

	base := op.SpawnSubagentRequest{
		Name: "worker",
		Role: "reviewer",
		Text: "Audit this diff",
	}
	baseDigest, err := computeSubagentStartIntentDigest(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := base
	trimmed.Name = "  worker  "
	trimmed.Role = "  reviewer "
	trimmedDigest, err := computeSubagentStartIntentDigest(trimmed, nil)
	if err != nil || trimmedDigest != baseDigest {
		t.Fatalf("expected name/role trim invariance: %v", err)
	}
	mapA, err := computeSubagentStartIntentDigest(base, map[string]string{"a": "1", "b": "2"})
	if err != nil {
		t.Fatal(err)
	}
	mapB, err := computeSubagentStartIntentDigest(base, map[string]string{"b": "2", "a": "1"})
	if err != nil || mapA != mapB {
		t.Fatalf("expected deterministic map digest: %v", err)
	}

	variants := []struct {
		name string
		req  op.SpawnSubagentRequest
		acp  map[string]string
	}{
		{"conversation", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ConversationID: conv}, nil},
		{"text whitespace", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff "}, nil},
		{"provider", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ProviderID: prov}, nil},
		{"require acp", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", RequireACP: true}, nil},
		{"model", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", Model: "gpt-test"}, nil},
		{"explicit empty effort", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ReasoningEffort: &emptyEffort}, nil},
		{"high effort", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ReasoningEffort: &high}, nil},
		{"explicit empty tier", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ServiceTier: &emptyTier}, nil},
		{"priority tier", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", ServiceTier: &priority}, nil},
		{"explicit empty workspace", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", WorkspaceID: &empty}, nil},
		{"workspace", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", WorkspaceID: &ws}, nil},
		{"explicit empty workdir", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", WorkingDirectory: &empty}, nil},
		{"workdir", op.SpawnSubagentRequest{Name: "worker", Role: "reviewer", Text: "Audit this diff", WorkingDirectory: &dir}, nil},
		{"acp overrides", base, map[string]string{"mode": "plan"}},
	}
	for _, v := range variants {
		d, vErr := computeSubagentStartIntentDigest(v.req, v.acp)
		if vErr != nil {
			t.Fatalf("%s: %v", v.name, vErr)
		}
		if d == baseDigest {
			t.Errorf("%s produced the same digest as omitted base request", v.name)
		}
	}
}

func TestValidateSubagentSpawnInputDefersConversationIDAllocation(t *testing.T) {
	t.Parallel()
	parentConv := uuid.NewV7()
	req := op.SpawnSubagentRequest{
		ParentConversationID: parentConv.String(),
		Name:                 "  audit  ",
		Text:                 "check migration",
	}
	if err := validateSubagentSpawnInput(&req, parentConv); err != nil {
		t.Fatal(err)
	}
	if req.ConversationID != "" {
		t.Fatalf("ConversationID was allocated before idempotency lookup: %q", req.ConversationID)
	}
	if req.MessageID == "" {
		t.Fatal("expected MessageID to be assigned")
	}
	if req.Name != "audit" {
		t.Fatalf("expected trimmed name, got %q", req.Name)
	}
}

func TestEncodeSubagentOpeningMatchesNewSubmission(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	child := public.NewSessionID()
	msgID := uuid.NewV7()
	text := "  preserve full opening task text\nwith multiple lines  "
	cmd, err := newSubmission(msgID.String(), 1, &op.InputCommand{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text}); err != nil {
		t.Fatal(err)
	}
	tc, reason, err := turncontrol.EncodeSubagentOpening(store.SubagentStart{
		TenantID:       tenant,
		ChildSessionID: child,
		RequestID:      msgID,
		OpeningText:    text,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tc.Scope != store.ScopeClient || tc.MessageID != msgID.String() || tc.ExpectedTurnClock != 1 || reason != domain.WakeupReasonSteer {
		t.Fatalf("unexpected control header: %+v reason=%q", tc, reason)
	}
	if tc.Intent != cmd.control.Intent {
		t.Fatalf("intent mismatch:\n got: %s\nwant: %s", tc.Intent, cmd.control.Intent)
	}
	wantIn, _, err := turncontrol.DecodeTurnControl(cmd.control)
	if err != nil {
		t.Fatal(err)
	}
	gotIn, sys, err := turncontrol.DecodeTurnControl(tc)
	if err != nil || sys || gotIn.Text != wantIn.Text || gotIn.Text != text {
		t.Fatalf("decoded opening mismatch: sys=%t err=%v got=%q want=%q", sys, err, gotIn.Text, text)
	}
}

func TestDeliverOpeningControlCases(t *testing.T) {
	t.Parallel()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	tc := store.TurnControl{
		Scope:             store.ScopeClient,
		MessageID:         uuid.NewV7().String(),
		ExpectedTurnClock: 1,
		Intent:            `{"text":"hi"}`,
		Payload:           `{"text":"hi"}`,
	}

	// 1. Fresh delivery admits and wakes.
	wakes := 0
	fs := &fakeOpeningControlStore{
		checkFn: func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error) {
			return store.AdmissionState{}, nil
		},
		admitFn: func(_ context.Context, _ store.TurnKey, owner string, _ store.TurnControl) (bool, error) {
			if owner != "" {
				t.Fatalf("expected empty owner for opening delivery, got %q", owner)
			}
			return true, nil
		},
	}
	if err := turncontrol.DeliverOpeningControl(t.Context(), fs, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, key, tc, domain.WakeupReasonSteer); err != nil || fs.admits != 1 || wakes != 1 {
		t.Fatalf("fresh delivery: admits=%d wakes=%d err=%v", fs.admits, wakes, err)
	}

	// 2. Already admitted and unconsumed re-wakes without re-admitting.
	wakes = 0
	fs = &fakeOpeningControlStore{
		checkFn: func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error) {
			return store.AdmissionState{Admitted: true, Consumed: false}, nil
		},
		admitFn: func(context.Context, store.TurnKey, string, store.TurnControl) (bool, error) {
			t.Fatal("must not re-admit already admitted opening control")
			return false, nil
		},
	}
	if err := turncontrol.DeliverOpeningControl(t.Context(), fs, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, key, tc, domain.WakeupReasonSteer); err != nil || wakes != 1 {
		t.Fatalf("unconsumed retry: wakes=%d err=%v", wakes, err)
	}

	// 3. Already admitted and consumed is a no-op.
	wakes = 0
	fs = &fakeOpeningControlStore{
		checkFn: func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error) {
			return store.AdmissionState{Admitted: true, Consumed: true}, nil
		},
		admitFn: func(context.Context, store.TurnKey, string, store.TurnControl) (bool, error) {
			t.Fatal("must not re-admit consumed opening control")
			return false, nil
		},
	}
	if err := turncontrol.DeliverOpeningControl(t.Context(), fs, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, key, tc, domain.WakeupReasonSteer); err != nil || wakes != 0 {
		t.Fatalf("consumed retry: wakes=%d err=%v", wakes, err)
	}

	// 4. Foreign active owner defers instead of queueing behind it.
	fs = &fakeOpeningControlStore{
		checkFn: func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error) {
			return store.AdmissionState{Current: "other-owner"}, nil
		},
		admitFn: func(context.Context, store.TurnKey, string, store.TurnControl) (bool, error) {
			t.Fatal("must not queue opening behind foreign owner")
			return false, nil
		},
	}
	if err := turncontrol.DeliverOpeningControl(t.Context(), fs, func(context.Context, domain.WakeupRequest) error {
		return nil
	}, key, tc, domain.WakeupReasonSteer); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("foreign owner: err=%v, want ErrTurnConflict", err)
	}

	// 5. Concurrent admit race recovers via CheckAdmission.
	wakes = 0
	calls := 0
	fs = &fakeOpeningControlStore{
		checkFn: func(context.Context, store.TurnKey, store.TurnControl) (store.AdmissionState, error) {
			calls++
			if calls == 1 {
				return store.AdmissionState{}, nil
			}
			return store.AdmissionState{Admitted: true, Consumed: false}, nil
		},
		admitFn: func(context.Context, store.TurnKey, string, store.TurnControl) (bool, error) {
			return false, store.ErrTurnConflict
		},
	}
	if err := turncontrol.DeliverOpeningControl(t.Context(), fs, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, key, tc, domain.WakeupReasonSteer); err != nil || wakes != 1 || calls != 2 {
		t.Fatalf("race recovery: calls=%d wakes=%d err=%v", calls, wakes, err)
	}
}

func TestSubagentSnapshotAndProviderEquality(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	provID := llm.NewProviderID()
	a := domain.LlmSettingsSnapshotPayload{
		ProviderID: provID,
		Protocol:   llm.ProtocolResponses,
		Model:      "gpt-test",
		Cwd:        &domain.WorkspaceCwd{EnvironmentID: "wrk_1", Path: "."},
	}
	b := a
	if !sameLlmSettingsSnapshot(a, b) {
		t.Fatal("identical settings snapshots did not match")
	}
	b.Model = "gpt-other"
	if sameLlmSettingsSnapshot(a, b) {
		t.Fatal("different settings snapshots matched")
	}
	pv := store.ProviderView{ID: provID, Protocol: llm.ProtocolResponses, Enabled: true, UpdatedAt: now}
	if !sameSubagentProviderSnapshot(pv, pv) {
		t.Fatal("identical provider views did not match")
	}
	disabled := pv
	disabled.Enabled = false
	if sameSubagentProviderSnapshot(pv, disabled) {
		t.Fatal("disabled provider matched enabled snapshot")
	}
	updated := pv
	updated.UpdatedAt = now.Add(time.Second)
	if sameSubagentProviderSnapshot(pv, updated) {
		t.Fatal("updated provider matched older snapshot")
	}
}
