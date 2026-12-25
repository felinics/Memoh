package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestTurnStoreNilAndUnconfiguredGuardsDoNotPanic(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	lease := TurnLease{TurnKey: key, Token: "lease-token"}

	assertDepErr := func(name string, err error) {
		t.Helper()
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindDependency || ae.Code != public.CodeStoreFailed {
			t.Fatalf("%s err = %v, want KindDependency/%s", name, err, public.CodeStoreFailed)
		}
	}

	for label, ts := range map[string]*TurnStore{
		"nil receiver": nil,
		"nil client":   {},
	} {
		_, err := ts.Subscribe(ctx, key)
		assertDepErr(label+" Subscribe", err)

		_, err = ts.SubscribeState(ctx, key)
		assertDepErr(label+" SubscribeState", err)

		_, err = ts.SubscribeControl(ctx, key)
		assertDepErr(label+" SubscribeControl", err)

		_, err = ts.Inspect(ctx, key)
		assertDepErr(label+" Inspect", err)

		_, _, err = ts.Target(ctx, key)
		assertDepErr(label+" Target", err)

		_, err = ts.ActiveSessions(ctx, key.TenantID, []uuid.UUID{key.SessionID.UUID()})
		assertDepErr(label+" ActiveSessions", err)

		_, _, err = ts.Acquire(ctx, key)
		assertDepErr(label+" Acquire", err)

		assertDepErr(label+" Verify", ts.Verify(ctx, lease))
		assertDepErr(label+" VerifyRunning", ts.VerifyRunning(ctx, lease))
		assertDepErr(label+" SealForClose", ts.SealForClose(ctx, lease))
		assertDepErr(label+" UnsealClose", ts.UnsealClose(ctx, lease))

		_, err = ts.Read(ctx, key, "msg-1", "")
		assertDepErr(label+" Read", err)
	}
}

func TestHashLeaseTokenProducesIrreversibleDigest(t *testing.T) {
	t.Parallel()
	if got := hashLeaseToken("   "); got != "" {
		t.Fatalf("hashLeaseToken(blank) = %q, want empty", got)
	}
	const raw = "lease-secret-token"
	got := hashLeaseToken(" " + raw + " ")
	sum := sha256.Sum256([]byte(raw))
	want := hex.EncodeToString(sum[:])
	if got != want || got == raw || len(got) != 64 {
		t.Fatalf("hashLeaseToken = %q, want 64-char sha256 hex %q", got, want)
	}
}
