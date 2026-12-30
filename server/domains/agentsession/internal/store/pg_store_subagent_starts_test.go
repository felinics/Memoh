package store

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

func TestValidateCreateSubagentStartParams(t *testing.T) {
	t.Parallel()
	validDigest := sha256.Sum256([]byte("intent"))
	validID := uuid.NewV7()

	for _, tc := range []struct {
		name   string
		params CreateSubagentStartParams
		wantOK bool
	}{
		{
			name:   "valid",
			params: CreateSubagentStartParams{RequestID: validID, IntentDigest: validDigest[:], OpeningText: "run audit"},
			wantOK: true,
		},
		{
			name:   "nil request id",
			params: CreateSubagentStartParams{IntentDigest: validDigest[:], OpeningText: "run audit"},
			wantOK: false,
		},
		{
			name:   "short digest",
			params: CreateSubagentStartParams{RequestID: validID, IntentDigest: validDigest[:16], OpeningText: "run audit"},
			wantOK: false,
		},
		{
			name:   "blank opening text",
			params: CreateSubagentStartParams{RequestID: validID, IntentDigest: validDigest[:], OpeningText: "   \n\t"},
			wantOK: false,
		},
		{
			name:   "nul opening text",
			params: CreateSubagentStartParams{RequestID: validID, IntentDigest: validDigest[:], OpeningText: "run\x00audit"},
			wantOK: false,
		},
		{
			name:   "invalid utf8 opening text",
			params: CreateSubagentStartParams{RequestID: validID, IntentDigest: validDigest[:], OpeningText: string([]byte{0xff, 0xfe})},
			wantOK: false,
		},
	} {
		err := validateCreateSubagentStartParams(tc.params)
		if (err == nil) != tc.wantOK {
			t.Errorf("%s: err = %v, wantOK = %t", tc.name, err, tc.wantOK)
		}
	}
}

func TestSubagentStartFromModelClonesAndNormalizes(t *testing.T) {
	t.Parallel()
	digest := sha256.Sum256([]byte("canonical-intent"))
	digestCopy := append([]byte(nil), digest[:]...)
	created := time.Date(2026, 12, 29, 14, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	settled := created.Add(5 * time.Second)
	opening := "complete opening task"
	failure := "llmrequests.provider_disabled"

	pending := subagentStartFromModel(sqlcgen.AgentSessionSubagentStart{
		TenantID:            uuid.NewV7(),
		ParentSessionID:     uuid.NewV7(),
		RequestID:           uuid.NewV7(),
		ChildSessionID:      uuid.NewV7(),
		ChildConversationID: uuid.NewV7(),
		IntentDigest:        digestCopy,
		OpeningText:         &opening,
		State:               string(SubagentStartStatePending),
		CreatedAt:           created,
	})
	digestCopy[0] ^= 0xff
	if !bytes.Equal(pending.IntentDigest, digest[:]) {
		t.Fatal("IntentDigest was not cloned")
	}
	if pending.OpeningText != opening || pending.FailureCode != "" || pending.SettledAt != nil {
		t.Fatalf("unexpected pending start: %+v", pending)
	}
	if pending.CreatedAt.Location() != time.UTC {
		t.Fatalf("CreatedAt location = %v, want UTC", pending.CreatedAt.Location())
	}

	failed := subagentStartFromModel(sqlcgen.AgentSessionSubagentStart{
		TenantID:            pending.TenantID,
		ParentSessionID:     pending.ParentSessionID.UUID(),
		RequestID:           pending.RequestID,
		ChildSessionID:      pending.ChildSessionID.UUID(),
		ChildConversationID: pending.ChildConversationID,
		IntentDigest:        digest[:],
		State:               string(SubagentStartStateFailed),
		FailureCode:         &failure,
		CreatedAt:           created,
		SettledAt:           &settled,
	})
	if failed.OpeningText != "" || failed.FailureCode != failure || failed.SettledAt == nil || failed.SettledAt.Location() != time.UTC {
		t.Fatalf("unexpected failed start: %+v", failed)
	}
}

func TestHasPendingSubagentStartSkipsRootSessions(t *testing.T) {
	t.Parallel()
	st := New()
	parent := public.NewSessionID()
	for _, sess := range []domain.Session{
		{TenantID: uuid.NewV7(), ID: public.NewSessionID(), SessionType: domain.SessionTypeRoot},
		{TenantID: uuid.NewV7(), ID: public.NewSessionID(), SessionType: domain.SessionTypeSubagent},
		{TenantID: uuid.NewV7(), ID: public.NewSessionID(), SessionType: domain.SessionTypeRoot, ParentSessionID: &parent},
	} {
		pending, err := st.HasPendingSubagentStart(t.Context(), nil, sess)
		if err != nil || pending {
			t.Fatalf("HasPendingSubagentStart(%+v) = (%t, %v), want (false, nil)", sess, pending, err)
		}
	}
}
