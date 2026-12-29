package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestStreamTailRejectsReplacementAcrossLeaseHandoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := NewTurnStore(client)
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := TurnControl{MessageID: "owner", Payload: `{"text":"start"}`}
	if _, err := queue.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := queue.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire: %t, %v", acquired, err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("opening delivery: %+v, %v", view, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, view.Pending[0], 9); err != nil {
		t.Fatal(err)
	}
	if err = queue.Append(ctx, lease, owner.MessageID, `{"request":3}`); err != nil {
		t.Fatal(err)
	}
	checkTail := func(id string, want StreamTail) {
		t.Helper()
		if tail, readErr := queue.ReadStreamTail(ctx, key, id); readErr != nil || tail != want {
			t.Fatalf("stream tail for %q: %+v, %v, want %+v", id, tail, readErr, want)
		}
	}
	checkTail("other", StreamTail{})
	checkTail(owner.MessageID, StreamTail{HasFrame: true, Payload: `{"request":3}`, HasStartCommitIndex: true, StartCommitIndex: 9})
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt := base + ":receipt:owner"
	if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", uuid.NewV4().String()).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	checkTail(owner.MessageID, StreamTail{})
	sub, err := queue.Subscribe(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	if err = queue.Renew(ctx, lease, owner.MessageID); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if signal, nextErr := sub.Next(wait); nextErr != nil || signal.Reconnected {
		t.Fatalf("mismatch did not wake stream readers: %+v, %v", signal, nextErr)
	}
	if err = raw.Do(ctx, raw.B().Expire().Key(receipt).Seconds(0).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	next, acquired, err := queue.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("takeover: %t, %v", acquired, err)
	}
	checkTail(owner.MessageID, StreamTail{})
	if err = queue.Append(ctx, next, owner.MessageID, "wrong"); !errors.Is(err, ErrTurnDeliveryMismatch) {
		t.Fatalf("append after receipt expiry: %v", err)
	}
	if _, err = queue.Finish(ctx, next, owner, TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
	if n, readErr := raw.Do(ctx, raw.B().Exists().Key(receipt).Build()).AsInt64(); readErr != nil || n != 0 {
		t.Fatalf("recreated foreign receipt: %d, %v", n, readErr)
	}
	if marked, readErr := raw.Do(ctx, raw.B().Hexists().Key(base).Field("current_stream_mismatched").Build()).AsInt64(); readErr != nil || marked != 0 {
		t.Fatalf("settlement retained mismatch: %d, %v", marked, readErr)
	}
}

func TestBatchFramesUseOpeningDeliveryOnCluster(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.ConnectCluster(t).NewClient(t)
	queue := NewTurnStore(client)
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := TurnControl{MessageID: "owner", Payload: `{"text":"hello"}`}
	if _, err := queue.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("opening delivery: %+v, %v", view, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, view.Pending[0], 9); err != nil {
		t.Fatal(err)
	}
	if err = queue.AppendBatch(ctx, lease, owner.MessageID, "first", "second"); err != nil {
		t.Fatal(err)
	}
	page, err := queue.Read(ctx, key, owner.MessageID, "")
	if err != nil || len(page.Frames) != 2 || page.Frames[0].Payload != "first" || page.Frames[1].Payload != "second" {
		t.Fatalf("batch: %+v, %v", page, err)
	}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt := base + ":receipt:owner"
	if first, getErr := raw.Do(ctx, raw.B().Hget().Key(receipt).Field("stream_first").Build()).ToString(); getErr != nil || first != page.Frames[0].Offset {
		t.Fatalf("first offset: %q, %v", first, getErr)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", uuid.NewV4().String()).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.AppendBatch(ctx, lease, owner.MessageID, "third", "fourth"); !errors.Is(err, ErrTurnDeliveryMismatch) {
		t.Fatalf("mismatched batch: %v", err)
	}
	if n, readErr := raw.Do(ctx, raw.B().Xlen().Key(base+":stream:owner").Build()).AsInt64(); readErr != nil || n != 2 {
		t.Fatalf("mismatched batch changed the stream: %d, %v", n, readErr)
	}
}

func TestStreamDeliverySurvivesReceiptExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.ConnectCluster(t).NewClient(t)
	queue := NewTurnStore(client)
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := TurnControl{MessageID: "owner", Payload: `{"text":"hello"}`}
	if _, err := queue.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := queue.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire: %t, %v", acquired, err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("opening delivery: %+v, %v", view, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, view.Pending[0], 9); err != nil {
		t.Fatal(err)
	}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt, stream := base+":receipt:owner", base+":stream:owner"
	delivery, err := raw.Do(ctx, raw.B().Hget().Key(base).Field("current_delivery").Build()).ToString()
	if err != nil || delivery == "" {
		t.Fatalf("missing owner delivery: %v", err)
	}
	const first, second, third = `{"request":1}`, `{"request":2}`, `{"request":3}`
	if err = queue.Append(ctx, lease, owner.MessageID, first); err != nil {
		t.Fatal(err)
	}
	// A producer may place metadata before the payload.
	secondID, err := raw.Do(ctx, raw.B().Xadd().Key(stream).Id("*").FieldValue().
		FieldValue("delivery", delivery).FieldValue("extra", "unused").FieldValue("payload", second).Build()).ToString()
	if err != nil {
		t.Fatal(err)
	}
	if n, expireErr := raw.Do(ctx, raw.B().Pexpire().Key(receipt).Milliseconds(150).Build()).AsInt64(); expireErr != nil || n != 1 {
		t.Fatalf("expire receipt: %d, %v", n, expireErr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		n, existsErr := raw.Do(ctx, raw.B().Exists().Key(receipt).Build()).AsInt64()
		if existsErr != nil || time.Now().After(deadline) {
			t.Fatalf("receipt did not expire: %d, %v", n, existsErr)
		}
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	page, err := queue.Read(ctx, key, owner.MessageID, "")
	if err != nil || page.Result != nil || len(page.Frames) != 2 || page.Frames[0].Payload != first || page.Frames[1] != (TurnFrame{Offset: secondID, Payload: second}) {
		t.Fatalf("read after expiry: %+v, %v", page, err)
	}
	want := StreamTail{HasFrame: true, Payload: second, HasStartCommitIndex: true, StartCommitIndex: 9}
	if tail, tailErr := queue.ReadStreamTail(ctx, key, owner.MessageID); tailErr != nil || tail != want {
		t.Fatalf("tail after expiry: %+v, %v", tail, tailErr)
	}
	if n, existsErr := raw.Do(ctx, raw.B().Exists().Key(receipt).Build()).AsInt64(); existsErr != nil || n != 0 {
		t.Fatalf("read recreated the expired receipt: %d, %v", n, existsErr)
	}
	if err = queue.Append(ctx, lease, owner.MessageID, third); err != nil {
		t.Fatal(err)
	}
	if restored, getErr := raw.Do(ctx, raw.B().Hget().Key(receipt).Field("delivery").Build()).ToString(); getErr != nil || restored != delivery {
		t.Fatalf("wrong restored delivery: %q, %v", restored, getErr)
	}
	if more, finishErr := queue.Finish(ctx, lease, owner, TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("finish: more=%t err=%v", more, finishErr)
	}
	resumed, err := queue.Read(ctx, key, owner.MessageID, secondID)
	if err != nil || resumed.Result == nil || resumed.Result.Clock != 1 || resumed.Result.Code != "" || len(resumed.Frames) != 1 || resumed.Frames[0].Payload != third {
		t.Fatalf("resume settled stream: %+v, %v", resumed, err)
	}
}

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

		_, err = ts.ActiveSessions(ctx, key.TenantID, []uuid.UUID{key.SessionID.UUID()})
		assertDepErr(label+" ActiveSessions", err)

		_, _, err = ts.Acquire(ctx, key)
		assertDepErr(label+" Acquire", err)

		assertDepErr(label+" Verify", ts.Verify(ctx, lease))
		assertDepErr(label+" VerifyRunning", ts.VerifyRunning(ctx, lease))
		assertDepErr(label+" RenewSnapshot", ts.RenewSnapshot(ctx, lease, TurnSnapshot{}))
		_, err = ts.VerifyDispatch(ctx, lease, 1)
		assertDepErr(label+" VerifyDispatch", err)
		_, err = ts.SealForClose(ctx, lease, CancelCommand{}, false)
		assertDepErr(label+" SealForClose", err)
		_, _, err = ts.SealStandaloneWrite(ctx, lease)
		assertDepErr(label+" SealStandaloneWrite", err)
		assertDepErr(label+" UnsealClose", ts.UnsealClose(ctx, lease))
		entry, _ := decodeControl("broken", 0, 1)
		assertDepErr(label+" Consume", ts.Consume(ctx, lease, entry, TurnResult{Code: public.CodeInvalidPayload}))
		_, err = ts.Finish(ctx, lease, TurnControl{Scope: ScopeSystem, MessageID: "recovery"}, TurnResult{})
		assertDepErr(label+" Finish system control", err)
		_, err = ts.FinishCancel(ctx, lease, "stop-1", TurnResult{})
		assertDepErr(label+" FinishCancel", err)
		_, err = ts.ClaimDueRecovery(ctx, key, RecoveryClaimOptions{})
		assertDepErr(label+" ClaimDueRecovery", err)
		_, err = ts.ScanBucketDueRecoveryAfter(ctx, 0, time.Now(), nil, 10)
		assertDepErr(label+" ScanBucketDueRecoveryAfter", err)
		_, err = ts.ApplyRecoveryClaim(ctx, RecoveryClaim{TurnKey: key}, RecoveryDecision{Action: RecoveryActionRemove})
		assertDepErr(label+" ApplyRecoveryClaim", err)
		_, err = ts.VerifyRecoveryClaim(ctx, RecoveryClaim{TurnKey: key})
		assertDepErr(label+" VerifyRecoveryClaim", err)

		_, err = ts.Read(ctx, key, "msg-1", "")
		assertDepErr(label+" Read", err)

		system := TurnControl{
			Scope:     ScopeSystem,
			MessageID: "sys:event:1",
			Payload:   `{"system":{"kind":"event_ready","event_ready":{"instance_id":"inst-1","event_id":"ask:1:answered"}}}`,
		}
		_, err = ts.AdmitSystemControl(ctx, key, system)
		assertDepErr(label+" AdmitSystemControl", err)

		err = ts.CancelTurn(ctx, key, TurnTarget{RevertClock: 0, TurnClock: 1}, TurnCancelAuth{OriginTurnClock: 1, CurrentTurnClock: 1}, "stop-1", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
		assertDepErr(label+" CancelTurn", err)

		client := TurnControl{Scope: ScopeClient, MessageID: "msg-1"}
		client.Raw, _ = client.envelope("0")
		system.Raw, _ = system.envelope("0")
		_, err = ts.AckAndInspect(ctx, lease, client, -1, TurnTarget{RevertClock: 0, TurnClock: 1})
		assertDepErr(label+" AckAndInspect", err)
		assertDepErr(label+" AckInternal", ts.AckInternal(ctx, lease, system, "sys:owner", InternalTurnTarget{RevertClock: 0, OriginTurnClock: 1, TurnClock: 2}))
		assertDepErr(label+" SetTurnClock", ts.SetTurnClock(ctx, lease, InternalTurnTarget{RevertClock: 0, OriginTurnClock: 1, TurnClock: 2}))

		_, err = ts.ReleaseSilent(ctx, lease, system, "")
		assertDepErr(label+" ReleaseSilent", err)

		_, err = ts.DeferSystemControl(ctx, lease, DeferSystemControlParams{Control: system})
		assertDepErr(label+" DeferSystemControl", err)

		_, err = ts.FinishCancel(ctx, lease, "stop-1", TurnResult{Clock: 1})
		assertDepErr(label+" FinishCancel", err)
	}
}

func TestStandaloneSealSurvivesLeaseHandoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	queue := NewTurnStore(redistest.Connect(t).NewClient(t))
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	c := TurnControl{MessageID: "form", ExpectedTurnClock: 2, SessionScoped: true, Payload: `{"expected_revert_clock":1}`}
	if _, err := queue.AdmitControl(ctx, key, "", c); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := queue.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire: %t, %v", acquired, err)
	}
	first, fresh, err := queue.SealStandaloneWrite(ctx, lease)
	if err != nil || !fresh || first.Cancel != nil || len(first.Pending) != 1 || first.Pending[0].Corrupted {
		t.Fatalf("initial seal: fresh=%t view=%+v err=%v", fresh, first, err)
	}
	if wake, releaseErr := queue.Relinquish(ctx, lease, true); releaseErr != nil || !wake {
		t.Fatalf("handoff: %t, %v", wake, releaseErr)
	}
	next, acquired, err := queue.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("takeover: %t, %v", acquired, err)
	}
	if err = queue.UnsealClose(ctx, lease); !errors.Is(err, ErrTurnLeaseLost) {
		t.Fatalf("former owner unsealed the write: %v", err)
	}
	view, fresh, err := queue.SealStandaloneWrite(ctx, next)
	if err != nil || fresh || len(view.Pending) != 1 || view.Pending[0] != first.Pending[0] {
		t.Fatalf("inherited seal: fresh=%t view=%+v err=%v", fresh, view, err)
	}
	if err = queue.Cancel(ctx, key, c.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("late stop bypassed seal: %v", err)
	}
	if more, finishErr := queue.Finish(ctx, next, view.Pending[0], TurnResult{}); finishErr != nil || more {
		t.Fatalf("finish: %t, %v", more, finishErr)
	}
	c.ExpectedTurnClock++
	if prior, lookupErr := queue.CheckAdmission(ctx, key, c); lookupErr != nil || !prior.Admitted || !prior.Consumed {
		t.Fatalf("cross-turn receipt: %+v, %v", prior, lookupErr)
	}
	c.SessionScoped = false
	if _, err = queue.CheckAdmission(ctx, key, c); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("ordinary receipt accepted another turn: %v", err)
	}
	c.SessionScoped, c.Payload = true, `{"expected_revert_clock":2}`
	if _, err = queue.CheckAdmission(ctx, key, c); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("session receipt accepted another revision: %v", err)
	}
}

func TestPreAckFailureDistinguishesInputFromControl(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	queue := NewTurnStore(redistest.Connect(t).NewClient(t))
	for _, rejected := range []bool{false, true} {
		key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		c := TurnControl{MessageID: "head", Payload: `{}`}
		if _, err := queue.AdmitControl(ctx, key, "", c); err != nil {
			t.Fatal(err)
		}
		lease, acquired, err := queue.Acquire(ctx, key)
		if err != nil || !acquired {
			t.Fatalf("acquire: %t, %v", acquired, err)
		}
		if err = queue.Cancel(ctx, key, c.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
			t.Fatal(err)
		}
		view, fresh, err := queue.SealStandaloneWrite(ctx, lease)
		if err != nil || fresh || view.Cancel == nil || len(view.Pending) != 1 {
			t.Fatalf("stop before seal: fresh=%t view=%+v err=%v", fresh, view, err)
		}
		result := TurnResult{InputRejected: rejected, Code: apperr.CodeRPCCanceled}
		if more, finishErr := queue.Finish(ctx, lease, view.Pending[0], result); finishErr != nil || more {
			t.Fatalf("finish: %t, %v", more, finishErr)
		}
		view, err = queue.Inspect(ctx, key)
		if err != nil || view.Phase != "failed" || view.InputRejected != rejected || view.Active() {
			t.Fatalf("input rejected=%t: view=%+v err=%v", rejected, view, err)
		}
	}
}

func TestTurnControlPreservesCorruptNeighborsAndExactVersion(t *testing.T) {
	t.Parallel()
	const version = int64(1<<53 + 1)
	client := TurnControl{MessageID: "same", ExpectedTurnClock: 9, Payload: "opaque\x00\xff"}
	system := TurnControl{MessageID: client.MessageID, Scope: ScopeSystem, Payload: `{}`}
	first, delivery := client.envelope("9")
	last, _ := system.envelope("0")
	badClock := strings.Replace(first, "\x009\x00", "\x009223372036854775808\x00", 1)
	list := []string{first, badClock, "", "unframed", strings.Replace(first, "client", "other", 1), last}
	entries := decodePendingControls(list, version)
	if len(entries) != len(list) {
		t.Fatalf("got %d entries, want %d", len(entries), len(list))
	}
	for i, c := range entries {
		damaged := i > 0 && i < len(list)-1
		if c.Raw != list[i] || c.Version != version || c.Index != i || c.Corrupted != damaged {
			t.Fatalf("entry %d = %+v, want original bytes and damaged=%t", i, c, damaged)
		}
	}
	if entries[0].Scope != ScopeClient || entries[0].Payload != client.Payload || entries[0].ExpectedTurnClock != 9 || entries[len(entries)-1].Scope != ScopeSystem {
		t.Fatalf("valid entries changed: %+v", entries)
	}
	if c, got := decodeControl(badClock, 1, version); got != delivery || c.MessageID != client.MessageID || c.Payload != client.Payload {
		t.Fatalf("bad clock lost the original delivery: %+v", c)
	}
	if entries[4].MessageID != "" || entries[4].suffixes() != nil {
		t.Fatal("unknown scope should not select a receipt")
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

func TestParseRecoveryMemberRequiresCanonicalEncoding(t *testing.T) {
	t.Parallel()
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	canonical, err := EncodeRecoveryMember(key)
	if err != nil {
		t.Fatalf("EncodeRecoveryMember: %v", err)
	}
	parsed, err := ParseRecoveryMember(canonical)
	if err != nil || parsed != key {
		t.Fatalf("ParseRecoveryMember(canonical) = (%+v, %v), want %+v", parsed, err, key)
	}
	tenantPart, sessionPart, _ := strings.Cut(canonical, ":")
	upperTenant := strings.ToUpper(tenantPart) + ":" + sessionPart
	if upperTenant == canonical {
		t.Fatal("expected uppercase tenant UUID to differ from canonical encoding")
	}
	if _, err := ParseRecoveryMember(upperTenant); err == nil {
		t.Fatalf("ParseRecoveryMember(%q) succeeded, want error for non-canonical uppercase tenant UUID", upperTenant)
	}
}
