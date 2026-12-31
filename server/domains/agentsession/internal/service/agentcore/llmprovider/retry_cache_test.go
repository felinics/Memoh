package llmprovider

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestDynamicTrimBudgetsForSmallerAndUnknownWindows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		limit            int64
		bounded          bool
		wantBudget, want int64
	}{
		{0, false, 64000, 48000},
		{256000, true, 64000, 48000},
		{1000000, true, 64000, 48000},
		{200000, true, 50000, 37500},
		{128000, true, 32000, 24000},
		{32768, true, 8192, 6144},
		{2048, true, 1024, 768},
		{0, true, 1024, 768},
	} {
		budget, fresh := trimBudgetsForInputBudget(tc.limit, tc.bounded)
		if budget != tc.wantBudget || fresh != tc.want {
			t.Errorf("limit=%d bounded=%t: got (%d,%d), want (%d,%d)", tc.limit, tc.bounded, budget, fresh, tc.wantBudget, tc.want)
		}
	}
}

func TestComputeRetryDelayExponentialBackoffAndRetryAfter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	zeroRand := func(int64) int64 { return 0 }
	maxRand := func(n int64) int64 { return n - 1 }

	// Attempt 1..6 base = 1s, 2s, 4s, 8s, 16s, 30s with +/-10% jitter.
	wantLow := []time.Duration{900 * time.Millisecond, 1800 * time.Millisecond, 3600 * time.Millisecond, 7200 * time.Millisecond, 14400 * time.Millisecond, 27 * time.Second}
	wantHigh := []time.Duration{1100 * time.Millisecond, 2200 * time.Millisecond, 4400 * time.Millisecond, 8800 * time.Millisecond, 17600 * time.Millisecond, 30 * time.Second}
	for i := range 6 {
		attempt := i + 1
		if got := computeRetryDelayWithRand(attempt, nil, now, zeroRand); got != wantLow[i] {
			t.Errorf("attempt %d low = %v, want %v", attempt, got, wantLow[i])
		}
		if got := computeRetryDelayWithRand(attempt, nil, now, maxRand); got != wantHigh[i] {
			t.Errorf("attempt %d high = %v, want %v", attempt, got, wantHigh[i])
		}
	}

	// Retry-After overrides lower local delay and is capped at 30s.
	if got := computeRetryDelayWithRand(1, &llm.ProtocolError{RetryAfter: 12 * time.Second}, now, zeroRand); got != 12*time.Second {
		t.Fatalf("Retry-After seconds = %v, want 12s", got)
	}
	at := now.Add(45 * time.Second)
	if got := computeRetryDelayWithRand(1, &llm.ProtocolError{RetryAfterAt: &at}, now, zeroRand); got != 30*time.Second {
		t.Fatalf("Retry-After HTTP-date capped = %v, want 30s", got)
	}
}

func TestTransientRetryCandidateSafetyMatrix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		err      error
		started  bool
		stateful bool
		want     bool
	}{
		{"http_429", &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true}, false, false, true},
		{"http_408", &llm.ProtocolError{StatusCode: http.StatusRequestTimeout, Retryable: true}, false, false, true},
		{"http_503", &llm.ProtocolError{StatusCode: http.StatusServiceUnavailable, Retryable: true}, false, false, true},
		{"stateless_idle_timeout", &llm.ProtocolError{Code: "stream_idle_timeout", Retryable: true, OutcomeUncertain: true}, false, false, true},
		{"stateless_truncated", &llm.ProtocolError{Code: "stream_truncated", Retryable: true, OutcomeUncertain: true}, false, false, true},
		{"stateful_idle_timeout_blocked", &llm.ProtocolError{Code: "stream_idle_timeout", Retryable: true, OutcomeUncertain: true}, false, true, false},
		{"post_output_blocked", &llm.ProtocolError{StatusCode: http.StatusServiceUnavailable, Retryable: true}, true, false, false},
		{"permanent_400_blocked", &llm.ProtocolError{StatusCode: http.StatusBadRequest, Retryable: false}, false, false, false},
		{"yield_blocked", errors.Join(domain.ErrDispatchYielded, &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true}), false, false, false},
	} {
		_, ok := transientRetryCandidate(ctx, tc.err, tc.started, tc.stateful)
		if ok != tc.want {
			t.Errorf("%s: transientRetryCandidate = %t, want %t", tc.name, ok, tc.want)
		}
	}
}

func TestNativeCompactionReplayAndFallback(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.Session.ID = public.NewSessionID()
	s.Session.TenantID = uuid.NewV7()
	s.Session.RevertClock = 1
	s.Session.TurnClock = 2

	req := s.streamRequest([]llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}}, "")
	if req.PromptCacheKey != s.Session.ID.String() || req.ResponsesSessionKey == "" {
		t.Fatalf("streamRequest missing Responses cache/session routing: %+v", req)
	}

	cp := domain.CompactionHandoffPayload{
		ThroughCommitIndex: 1,
		Prefix: &domain.TrimCompactionPrefix{
			Items: []domain.TrimHistoryItem{{Kind: domain.PayloadTypeUserMessage, Text: "portable fallback"}},
		},
		NativeCompaction: &domain.NativeCompactionArtifact{
			ProviderID:       s.Settings.ProviderID,
			EndpointDigest:   s.profile.EndpointDigest,
			Model:            s.Settings.Model,
			ID:               "cmp_remote_1",
			EncryptedContent: "enc_blob_1",
		},
	}
	rows := []domain.CommitRecord{
		{CommitIndex: 2, CommitType: domain.CommitTypeCompactionPoint, Payload: cp},
		{CommitIndex: 3, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{Parts: replayText("next")}},
	}

	// 1. Same origin replays native CompactionItem.
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil || len(w.items) < 2 {
		t.Fatalf("same-origin native compaction replay: %+v, %v", w, err)
	}
	cmpItem, ok := w.items[0].(llm.CompactionItem)
	if !ok || cmpItem.ID != "cmp_remote_1" || cmpItem.EncryptedContent != "enc_blob_1" {
		t.Fatalf("expected CompactionItem first, got %#v", w.items[0])
	}
	if !encryptedItem(cmpItem) {
		t.Fatal("CompactionItem must be recognized as encrypted for invalid_encrypted_content self-heal")
	}

	// 2. Rejecting ciphertext (portableThrough >= checkpoint) smoothly falls back to local Prefix.
	s.portableThrough = 2
	wFallback, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatalf("portableThrough fallback failed: %v", err)
	}
	if msg, ok := wFallback.items[0].(llm.MessageItem); !ok || !strings.Contains(msg.Text, "portable fallback") {
		t.Fatalf("expected local Prefix fallback, got %#v", wFallback.items[0])
	}

	// 3. Switching model smoothly falls back to local Prefix.
	s.portableThrough = 0
	s.Settings.Model = "other-model"
	wSwitched, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatalf("model-switch fallback failed: %v", err)
	}
	if msg, ok := wSwitched.items[0].(llm.MessageItem); !ok || !strings.Contains(msg.Text, "portable fallback") {
		t.Fatalf("expected local Prefix on model switch, got %#v", wSwitched.items[0])
	}
}
