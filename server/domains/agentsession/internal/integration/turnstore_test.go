package integration_test

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// redisClusterSlot computes the standard CRC16-CCITT Redis Cluster slot (mod 16384),
// honoring the first non-empty {hash_tag} inside key.
func redisClusterSlot(key string) uint16 {
	tag := key
	if start := strings.IndexByte(key, '{'); start >= 0 {
		if end := strings.IndexByte(key[start+1:], '}'); end > 0 {
			tag = key[start+1 : start+1+end]
		}
	}
	var crc uint16
	for i := range len(tag) {
		crc ^= uint16(tag[i]) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc & 16383
}

func inspectedControl(t *testing.T, queue *store.TurnStore, lease store.TurnLease, index int, id string) store.TurnControl {
	t.Helper()
	view, err := queue.Inspect(t.Context(), lease.TurnKey)
	if err != nil || len(view.Pending) <= index || view.Pending[index].MessageID != id || view.Pending[index].Index != index || view.Pending[index].Version != view.Version {
		t.Fatalf("Inspect control %q at %d: (%+v, %v)", id, index, view, err)
	}
	return view.Pending[index]
}

func TestTurnAdmissionBeforeAck(t *testing.T) {
	ctx := t.Context()
	queue := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	push := func(id string, clock int64, owner string) error {
		t.Helper()
		_, err := queue.AdmitControl(ctx, key, owner, store.TurnControl{
			MessageID: id, ExpectedTurnClock: clock, Payload: `{}`,
		})
		return err
	}
	if err := push("first", 3, ""); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	if err = push("first", 3, ""); err != nil {
		t.Fatalf("same admission should be idempotent: %v", err)
	}
	if err = push("other", 3, ""); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("second admission before BeginTurn: %v", err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, inspectedControl(t, queue, lease, 0, "first"), -1); err != nil {
		t.Fatal(err)
	}
	// Both producers observed the same owner before either one appended.
	view, err := queue.Inspect(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"other", "third"} {
		if err := push(id, 4, view.MessageID); err != nil {
			t.Fatalf("append to acknowledged turn: %v", err)
		}
	}
	for _, id := range []string{"other", "third"} {
		if err := queue.Join(ctx, lease, inspectedControl(t, queue, lease, 0, id)); err != nil {
			t.Fatalf("join %s: %v", id, err)
		}
	}
	if more, err := queue.Finish(ctx, lease, store.TurnControl{MessageID: "first"}, store.TurnResult{Clock: 4}); err != nil || more {
		t.Fatalf("finish: more=%v, err=%v", more, err)
	}
	for _, id := range []string{"first", "other", "third"} {
		page, readErr := queue.Read(ctx, key, id, "")
		if readErr != nil || page.StreamID != "first" || page.Result == nil || *page.Result != (store.TurnResult{Clock: 4}) {
			t.Fatalf("joined receipt %q: %+v, %v", id, page, readErr)
		}
	}
	if err := push("late", 4, view.MessageID); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("append after owner finished: %v", err)
	}
}

func TestFinishUnacknowledgedHeadRequiresExactSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	control := store.TurnControl{MessageID: "standalone", Payload: `{"command":{"kind":"progress","text":"note"}}`}
	if _, err := queue.AdmitControl(ctx, key, "", control); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	first := inspectedControl(t, queue, lease, 0, control.MessageID)
	stale := first
	stale.Version--
	wrongIndex := first
	wrongIndex.Index++
	for _, entry := range []store.TurnControl{control, stale, wrongIndex} {
		if _, err = queue.Finish(ctx, lease, entry, store.TurnResult{}); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("accepted stale finish: %+v %v", entry, err)
		}
		if _, err = queue.FinishIndependent(ctx, lease, entry, store.TurnResult{}, ""); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("accepted stale independent finish: %+v %v", entry, err)
		}
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(first.Raw, "note", "changed", 1)
	if err = raw.Do(ctx, raw.B().Lset().Key(state+":controls").Index(0).Element(changed).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.Finish(ctx, lease, first, store.TurnResult{}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("accepted changed head: %v", err)
	}
	if _, err = queue.FinishIndependent(ctx, lease, first, store.TurnResult{}, ""); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("independent finish accepted changed head: %v", err)
	}
	current := inspectedControl(t, queue, lease, 0, first.MessageID)
	if current.Raw != changed || current.Version != first.Version {
		t.Fatalf("stale finish mutated queue: %+v", current)
	}
	if more, finishErr := queue.Finish(ctx, lease, current, store.TurnResult{}); finishErr != nil || more {
		t.Fatalf("exact finish: more=%t %v", more, finishErr)
	}
}

func TestFinishIndependentKeepsOpenTurnRecoverable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.ConnectCluster(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	progress := store.TurnControl{MessageID: "note", Payload: `{"command":{"kind":"progress","text":"saved"}}`}
	if _, err := queue.AdmitControl(ctx, key, "", progress); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	active := store.InternalTurnTarget{RevertClock: 1, OriginTurnClock: 3, TurnClock: 4}
	if err = queue.SetTurnClock(ctx, lease, active); err != nil {
		t.Fatal(err)
	}
	head := inspectedControl(t, queue, lease, 0, progress.MessageID)
	if err = queue.Cancel(ctx, key, progress.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	sealed, err := queue.SealForClose(ctx, lease, store.CancelCommand{}, false)
	if err != nil || sealed.Cancel == nil || sealed.Cancel.StopID == "" || sealed.Cancel.TargetMessageID != head.MessageID {
		t.Fatalf("missing queued stop: %+v %v", sealed, err)
	}
	stopID := sealed.Cancel.StopID
	stale := lease
	stale.Token = uuid.NewV4().String()
	if _, err = queue.FinishIndependent(ctx, stale, head, store.TurnResult{}, stopID); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("stale lease: %v", err)
	}
	for _, wrong := range []string{"", "other"} {
		if _, err = queue.FinishIndependent(ctx, lease, head, store.TurnResult{}, wrong); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("accepted wrong stop %q: %v", wrong, err)
		}
	}
	before, err := queue.Inspect(ctx, key)
	if err != nil || !before.Running || before.Cancel == nil || before.Cancel.StopID != stopID || !slices.Equal(before.Pending, []store.TurnControl{head}) {
		t.Fatalf("failed settlement changed the stop or its delivery: %+v %v", before, err)
	}
	if a, readErr := queue.CheckAdmission(ctx, key, progress); readErr != nil || !a.Admitted || a.Consumed {
		t.Fatalf("premature receipt: %+v %v", a, readErr)
	}
	if more, finishErr := queue.FinishIndependent(ctx, lease, head, store.TurnResult{}, stopID); finishErr != nil || more {
		t.Fatalf("finish independent progress: %t %v", more, finishErr)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.Running || view.Active() || view.Version != head.Version+1 || view.ActiveTarget == nil || *view.ActiveTarget != active {
		t.Fatalf("settlement lost the open interval or left work: %+v %v", view, err)
	}
	if page, readErr := queue.Read(ctx, key, progress.MessageID, ""); readErr != nil || page.Result == nil || *page.Result != (store.TurnResult{}) {
		t.Fatalf("progress inherited its stop: %+v %v", page, readErr)
	}
	claim, err := queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil || claim.Claim.Cancel != nil || claim.Claim.Closing || len(claim.Claim.Pending) != 0 {
		t.Fatalf("watchdog cannot recover the preceding turn cleanly: %+v %v", claim, err)
	}

	// With no stop, sealing must not leave the recovery worker a closed queue.
	progress.MessageID = "another"
	if _, err = queue.AdmitControl(ctx, key, "", progress); err != nil {
		t.Fatal(err)
	}
	lease, ok, err = queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("reacquire: %t %v", ok, err)
	}
	sealed, err = queue.SealForClose(ctx, lease, store.CancelCommand{}, false)
	if err != nil || sealed.Cancel != nil || len(sealed.Pending) != 1 {
		t.Fatalf("seal without stop: %+v %v", sealed, err)
	}
	if more, finishErr := queue.FinishIndependent(ctx, lease, sealed.Pending[0], store.TurnResult{}, ""); finishErr != nil || more {
		t.Fatalf("finish without stop: %t %v", more, finishErr)
	}
	claim, err = queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil || claim.Claim.Closing || len(claim.Claim.Pending) != 0 {
		t.Fatalf("sealed queue blocked recovery: %+v %v", claim, err)
	}
}

func TestFinishIndependentPreservesOtherDeliveriesAndTurnStops(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	queue := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	system := eventControl(t)
	client := store.TurnControl{MessageID: system.MessageID, Payload: `{"command":{"kind":"progress","text":"done"}}`}
	if _, err := queue.AdmitControl(ctx, key, "", client); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	stale := inspectedControl(t, queue, lease, 0, client.MessageID)
	if _, err = queue.AdmitSystemControl(ctx, key, system); err != nil {
		t.Fatal(err)
	}
	reason := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, StopCommandID: "stop-note"}
	if err = queue.Cancel(ctx, key, client.MessageID, reason); err != nil {
		t.Fatal(err)
	}
	head := inspectedControl(t, queue, lease, 0, client.MessageID)
	tail := inspectedControl(t, queue, lease, 1, system.MessageID)
	for _, wrong := range []store.TurnControl{stale, tail} {
		if _, err = queue.FinishIndependent(ctx, lease, wrong, store.TurnResult{}, reason.StopCommandID); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("accepted wrong delivery: %+v %v", wrong, err)
		}
	}
	if more, finishErr := queue.FinishIndependent(ctx, lease, head, store.TurnResult{}, reason.StopCommandID); finishErr != nil || !more {
		t.Fatalf("missing wakeup for remaining control: %t %v", more, finishErr)
	}
	next, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("reacquire: %t %v", ok, err)
	}
	entry := inspectedControl(t, queue, next, 0, system.MessageID)
	if entry.Raw != tail.Raw || entry.Scope != store.ScopeSystem || entry.Corrupted || entry.Version != head.Version+1 {
		t.Fatalf("changed system delivery: %+v", entry)
	}
	target := store.TurnTarget{TurnClock: 2}
	auth := store.TurnCancelAuth{OriginTurnClock: 2, CurrentTurnClock: 2}
	if err = queue.CancelTurn(ctx, key, target, auth, "stop-turn", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.FinishIndependent(ctx, next, entry, store.TurnResult{}, "stop-turn"); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("accepted turn-targeted stop: %v", err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || !view.Running || !slices.Equal(view.Pending, []store.TurnControl{entry}) || view.Cancel == nil ||
		view.Cancel.Target == nil || *view.Cancel.Target != target || view.Cancel.StopID != "stop-turn" {
		t.Fatalf("lost independent turn stop: %+v %v", view, err)
	}
}

func TestTurnControlIsolationAndExactRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	const firstVersion = int64(1<<53 + 1)
	if err = raw.Do(ctx, raw.B().Hset().Key(base).FieldValue().FieldValue("version", strconv.FormatInt(firstVersion-1, 10)).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	good := store.TurnControl{MessageID: "good", Payload: `{"text":"keep"}`}
	if _, err = queue.AdmitControl(ctx, key, "", good); err != nil {
		t.Fatal(err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.Version != firstVersion || len(view.Pending) != 1 {
		t.Fatalf("opening view = (%+v, %v)", view, err)
	}
	// The first unreadable element and its identical twin must be independently removable.
	if err = raw.Do(ctx, raw.B().Lpush().Key(base+":controls").Element("ack:2").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Rpush().Key(base+":controls").Element("ack:2", "").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	before, err := queue.Inspect(ctx, key)
	if err != nil || len(before.Pending) != 4 || !before.Pending[0].Corrupted || before.Pending[1].Raw != view.Pending[0].Raw || !before.Pending[2].Corrupted || !before.Pending[3].Corrupted {
		t.Fatalf("mixed queue = (%+v, %v)", before, err)
	}
	claim, err := queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: time.Now().Add(time.Minute)})
	if err != nil || claim.Corrupt || claim.Claim == nil || !slices.Equal(claim.Claim.Pending, before.Pending) {
		t.Fatalf("claim must preserve mixed queue: (%+v, %v)", claim, err)
	}
	if result, applyErr := queue.ApplyRecoveryClaim(ctx, *claim.Claim, store.RecoveryDecision{Action: store.RecoveryActionWake}); applyErr != nil || !result.Wake {
		t.Fatalf("wake mixed queue = (%+v, %v)", result, applyErr)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire = (%t, %v)", ok, err)
	}
	invalid := store.TurnResult{Code: public.CodeInvalidPayload}
	if _, err = queue.AckAndInspect(ctx, lease, view.Pending[0], -1); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("same version but changed entry at index 0: %v", err)
	}
	if err = queue.Consume(ctx, lease, before.Pending[2], invalid); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, before.Pending[1], -1); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("stale version with same index and bytes: %v", err)
	}
	entry := inspectedControl(t, queue, lease, 1, good.MessageID)
	if entry.Version != firstVersion+1 || entry.Raw != view.Pending[0].Raw {
		t.Fatalf("wrong duplicate removed: %+v", entry)
	}
	if _, err = queue.AckAndInspect(ctx, lease, entry, -1); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = queue.Consume(ctx, lease, inspectedControl(t, queue, lease, 0, ""), invalid); err != nil {
			t.Fatal(err)
		}
	}
	if s, checkErr := queue.VerifyDispatch(ctx, lease, firstVersion+4); checkErr != nil || s != store.DispatchReady {
		t.Fatalf("dispatch after exact cleanup = (%v, %v)", s, checkErr)
	}
	if s, checkErr := queue.VerifyDispatch(ctx, lease, firstVersion+3); checkErr != nil || s != store.DispatchControlsChanged {
		t.Fatalf("inexact version matched = (%v, %v)", s, checkErr)
	}
	for _, id := range []string{"bad", "protected"} {
		if _, err = queue.AdmitControl(ctx, key, good.MessageID, store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: `{}`}); err != nil {
			t.Fatal(err)
		}
	}
	bad := inspectedControl(t, queue, lease, 0, "bad")
	badClock := strings.Replace(bad.Raw, "\x001\x00", "\x00?\x00", 1)
	if err = raw.Do(ctx, raw.B().Lset().Key(base+":controls").Index(0).Element(badClock).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"protected", good.MessageID} {
		forged := strings.Replace(badClock, "\x00bad\x00", "\x00"+id+"\x00", 1)
		if err = raw.Do(ctx, raw.B().Rpush().Key(base+":controls").Element(forged).Build()).Error(); err != nil {
			t.Fatal(err)
		}
		if err = queue.Consume(ctx, lease, inspectedControl(t, queue, lease, 2, id), invalid); err != nil {
			t.Fatal(err)
		}
		if page, readErr := queue.Read(ctx, key, id, ""); readErr != nil || page.Result != nil {
			t.Fatalf("damaged control settled unrelated %q: (%+v, %v)", id, page, readErr)
		}
	}
	if err = queue.Consume(ctx, lease, inspectedControl(t, queue, lease, 0, "bad"), invalid); err != nil {
		t.Fatal(err)
	}
	if page, readErr := queue.Read(ctx, key, "bad", ""); readErr != nil || page.Result == nil || page.Result.Code != public.CodeInvalidPayload {
		t.Fatalf("invalid receipt = (%+v, %v)", page, readErr)
	}
	original := store.TurnControl{MessageID: "bad", ExpectedTurnClock: 1, Payload: `{}`}
	if prior, checkErr := queue.CheckAdmission(ctx, key, original); checkErr != nil || !prior.Admitted || !prior.Consumed {
		t.Fatalf("damaged clock changed the original admission: %+v, %v", prior, checkErr)
	}
	if err = queue.Join(ctx, lease, inspectedControl(t, queue, lease, 0, "protected")); err != nil {
		t.Fatalf("surviving control: %v", err)
	}
}

func TestTurnDeliveryMismatchRequiresAnExactSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"owner"}`}
	if _, err = queue.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	changeDelivery := func(id, delivery string) {
		t.Helper()
		if setErr := raw.Do(ctx, raw.B().Hset().Key(base+":receipt:"+id).FieldValue().FieldValue("delivery", delivery).Build()).Error(); setErr != nil {
			t.Fatal(setErr)
		}
	}
	first := inspectedControl(t, queue, lease, 0, owner.MessageID)
	admitted, err := raw.Do(ctx, raw.B().Hget().Key(base+":receipt:owner").Field("delivery").Build()).ToString()
	if err != nil || admitted == "" {
		t.Fatalf("owner delivery missing: %v", err)
	}
	changeDelivery(owner.MessageID, uuid.NewV4().String())
	mismatched := inspectedControl(t, queue, lease, 0, owner.MessageID)
	for _, entry := range []store.TurnControl{first, mismatched} {
		if _, err = queue.AckAndInspect(ctx, lease, entry, -1); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
			t.Fatalf("AckAndInspect with mismatched delivery: %v", err)
		}
		if _, err = queue.AckAndInspect(ctx, lease, entry, 1); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
			t.Fatalf("AckAndInspect with stream start and mismatched delivery: %v", err)
		}
		if _, err = queue.Finish(ctx, lease, entry, store.TurnResult{}); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
			t.Fatalf("Finish head with mismatched delivery: %v", err)
		}
		if _, err = queue.FinishIndependent(ctx, lease, entry, store.TurnResult{}, ""); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
			t.Fatalf("FinishIndependent with mismatched delivery: %v", err)
		}
		entry.Version--
		if _, err = queue.Finish(ctx, lease, entry, store.TurnResult{}); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("Finish with stale version must conflict first: %v", err)
		}
	}
	changeDelivery(owner.MessageID, admitted)
	if err = queue.Consume(ctx, lease, mismatched, store.TurnResult{Code: public.CodeInvalidPayload}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("stale discard after delivery repair: %v", err)
	}
	if _, err = queue.Finish(ctx, lease, mismatched, store.TurnResult{}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("stale finish after delivery repair: %v", err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, first, -1); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.AdmitControl(ctx, key, owner.MessageID, store.TurnControl{MessageID: "later", ExpectedTurnClock: 1, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	entry := inspectedControl(t, queue, lease, 0, "later")
	if _, err = queue.FinishIndependent(ctx, lease, entry, store.TurnResult{}, ""); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("independent finish released an active owner: %v", err)
	}
	changeDelivery(entry.MessageID, uuid.NewV4().String())
	if err = queue.Join(ctx, lease, entry); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
		t.Fatalf("Join with mismatched delivery: %v", err)
	}
	if err = queue.Consume(ctx, lease, entry, store.TurnResult{}); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
		t.Fatalf("Consume with mismatched delivery: %v", err)
	}
	stale := entry
	stale.Version--
	if err = queue.Consume(ctx, lease, stale, store.TurnResult{Code: public.CodeInvalidPayload}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("stale discard must conflict: %v", err)
	}
	damaged := inspectedControl(t, queue, lease, 0, "later")
	if !damaged.Corrupted || damaged.Raw != entry.Raw || damaged.Version != entry.Version {
		t.Fatalf("unexpected queue after conflicts: %+v", damaged)
	}
	if err = queue.Consume(ctx, lease, damaged, store.TurnResult{Code: public.CodeInvalidPayload}); err != nil {
		t.Fatal(err)
	}
	if more, finishErr := queue.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("finish repaired admission: more=%t err=%v", more, finishErr)
	}
}

func TestAcknowledgedDeliveryReleasesWithoutTouchingForeignStream(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"owner"}`}
	lease := wdAcquireAndAck(t, queue, key, owner)
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	assertUnchanged := replaceOwnerReceipt(t, client, base, owner.MessageID)
	if err = queue.Append(ctx, lease, owner.MessageID, "not our stream"); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
		t.Fatalf("Append with mismatched delivery: %v", err)
	}
	if err = queue.Renew(ctx, lease, owner.MessageID); err != nil {
		t.Fatal(err)
	}
	assertUnchanged()
	if more, finishErr := queue.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("release mismatched owner: more=%t, err=%v", more, finishErr)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.Running || view.Active() || view.Version != 3 || isInRecoveryIndex(ctx, t, client, queue, key) {
		t.Fatalf("mismatched owner was not fully released: %+v, %v", view, err)
	}
	assertUnchanged()
}

// Snapshot both absolute expiry times: a transient keepalive must not extend
// a foreign receipt, and settlement must not shorten either lifetime.
func replaceOwnerReceipt(t *testing.T, client *kernelredis.Client, base, id string) func() {
	t.Helper()
	ctx := t.Context()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt, stream := base+":receipt:"+id, base+":stream:"+id
	foreign := uuid.NewV4().String()
	if n, setErr := raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", foreign).Build()).AsInt64(); setErr != nil || n != 0 {
		t.Fatalf("replace existing delivery: added=%d, err=%v", n, setErr)
	}
	if err = raw.Do(ctx, raw.B().Xadd().Key(stream).Id("*").FieldValue().FieldValue("payload", "foreign").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	expiresAt := func(key string) int64 {
		t.Helper()
		deadline, expiryErr := raw.Do(ctx, raw.B().Pexpiretime().Key(key).Build()).AsInt64()
		if expiryErr != nil || deadline <= 0 {
			t.Fatalf("missing expiry for %s: %d, %v", key, deadline, expiryErr)
		}
		return deadline
	}
	for _, k := range []string{receipt, stream} {
		if err = raw.Do(ctx, raw.B().Expire().Key(k).Seconds(90).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	receiptExpiry, streamExpiry := expiresAt(receipt), expiresAt(stream)
	before, err := raw.Do(ctx, raw.B().Hgetall().Key(receipt).Build()).AsStrMap()
	if err != nil || before["delivery"] != foreign || before["stream_first"] != "" {
		t.Fatalf("invalid foreign receipt fixture: %v", err)
	}
	return func() {
		t.Helper()
		after, readErr := raw.Do(ctx, raw.B().Hgetall().Key(receipt).Build()).AsStrMap()
		if readErr != nil || !maps.Equal(before, after) || expiresAt(receipt) != receiptExpiry {
			t.Fatalf("foreign receipt or expiry changed: %v", readErr)
		}
		frames, readErr := raw.Do(ctx, raw.B().Xrange().Key(stream).Start("-").End("+").Build()).AsXRange()
		if readErr != nil || len(frames) != 1 || frames[0].FieldValues["payload"] != "foreign" || expiresAt(stream) != streamExpiry {
			t.Fatalf("foreign stream or expiry changed: %v", readErr)
		}
	}
}

func TestAcknowledgedDeliveryFencesLostLeaseAndIdentityDrift(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"owner"}`}
	lease := wdAcquireAndAck(t, queue, key, owner)
	if _, err = queue.AdmitControl(ctx, key, owner.MessageID, store.TurnControl{MessageID: "next", ExpectedTurnClock: 1, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	assertUnchanged := replaceOwnerReceipt(t, client, base, owner.MessageID)
	if _, err = queue.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	next, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("takeover: %t, %v", ok, err)
	}
	if _, err = queue.SealForClose(ctx, next, store.CancelCommand{}, false); err != nil {
		t.Fatal(err)
	}
	before := inspectedControl(t, queue, next, 0, "next")
	assertFenced := func(l store.TurnLease) {
		t.Helper()
		if appendErr := queue.Append(ctx, l, owner.MessageID, "lost"); !errors.Is(appendErr, store.ErrTurnLeaseLost) {
			t.Fatalf("lost Append: %v", appendErr)
		}
		if renewErr := queue.Renew(ctx, l, owner.MessageID); !errors.Is(renewErr, store.ErrTurnLeaseLost) {
			t.Fatalf("lost Renew: %v", renewErr)
		}
		if more, finishErr := queue.Finish(ctx, l, owner, store.TurnResult{Clock: 1}); !errors.Is(finishErr, store.ErrTurnLeaseLost) || more {
			t.Fatalf("lost Finish: more=%t err=%v", more, finishErr)
		}
		view, inspectErr := queue.Inspect(ctx, key)
		if inspectErr != nil || !view.Running || view.MessageID != owner.MessageID || len(view.Pending) != 1 || view.Pending[0] != before {
			t.Fatalf("lost owner changed state: %+v, %v", view, inspectErr)
		}
		assertUnchanged()
	}
	assertFenced(lease)
	if err = queue.Verify(ctx, next); err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(base).FieldValue().FieldValue("current_delivery", uuid.NewV4().String()).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	assertFenced(next)
}

func TestAcknowledgedDeliveryRejectsOrphanedStreamCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"owner"}`}
	lease := wdAcquireAndAck(t, queue, key, owner)
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt := base + ":receipt:owner"
	if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("stream_first", "77-0").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hdel().Key(receipt).Field("delivery", "digest", "expected").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.Append(ctx, lease, owner.MessageID, "not ours"); !errors.Is(err, store.ErrTurnDeliveryMismatch) {
		t.Fatalf("Append on cursor-only receipt: %v", err)
	}
	if more, finishErr := queue.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("release owner with orphaned cursor: more=%t err=%v", more, finishErr)
	}
	if got, readErr := raw.Do(ctx, raw.B().Hgetall().Key(receipt).Build()).AsStrMap(); readErr != nil || !maps.Equal(got, map[string]string{"stream_first": "77-0"}) {
		t.Fatalf("orphaned cursor changed: %+v, %v", got, readErr)
	}
	if n, readErr := raw.Do(ctx, raw.B().Exists().Key(base+":stream:owner").Build()).AsInt64(); readErr != nil || n != 0 {
		t.Fatalf("created a stream for an orphaned cursor: %d, %v", n, readErr)
	}
}

func TestAcknowledgedDeliveryRecreatesExpiredReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"owner"}`}
	lease := wdAcquireAndAck(t, queue, key, owner)
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	original, err := raw.Do(ctx, raw.B().Hget().Key(base).Field("current_delivery").Build()).ToString()
	if err != nil || original == "" {
		t.Fatalf("owner delivery missing: %v", err)
	}
	if err = raw.Do(ctx, raw.B().Expire().Key(base+":receipt:owner").Seconds(0).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.Append(ctx, lease, owner.MessageID, `{"request":1}`); err != nil {
		t.Fatalf("Append after expiry: %v", err)
	}
	if restored, readErr := raw.Do(ctx, raw.B().Hget().Key(base+":receipt:owner").Field("delivery").Build()).ToString(); readErr != nil || restored != original {
		t.Fatalf("Append did not restore the original delivery: %v", readErr)
	}
	if more, finishErr := queue.Finish(ctx, lease, owner, store.TurnResult{}); finishErr != nil || more {
		t.Fatalf("Finish after receipt recreation: %t, %v", more, finishErr)
	}
	if page, readErr := queue.Read(ctx, key, owner.MessageID, ""); readErr != nil || page.Result == nil || len(page.Frames) != 1 {
		t.Fatalf("stream after receipt expiry: %+v, %v", page, readErr)
	}
}

func TestFinishIdleFencesConcurrentAdmissionAndStaleLeaseOnCluster(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.ConnectCluster(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	admit := func(id string) {
		t.Helper()
		if ok, err := queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: id, Payload: `{}`}); err != nil || !ok {
			t.Fatalf("admit %q: %t %v", id, ok, err)
		}
	}
	discard := func(id string) store.TurnLease {
		t.Helper()
		lease, ok, err := queue.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("acquire: %t %v", ok, err)
		}
		view, err := queue.Inspect(ctx, key)
		if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != id {
			t.Fatalf("expected only %q: %+v %v", id, view, err)
		}
		if err = queue.Consume(ctx, lease, view.Pending[0], store.TurnResult{Code: public.CodeInvalidPayload}); err != nil {
			t.Fatal(err)
		}
		return lease
	}
	admit("first")
	old := discard("first")
	admit("next")
	if err := queue.FinishIdle(ctx, old); !errors.Is(err, store.ErrTurnConflict) || !isInRecoveryIndex(ctx, t, client, queue, key) {
		t.Fatalf("idle cleanup raced with a new control: %v", err)
	}
	if wake, err := queue.Relinquish(ctx, old, false); err != nil || !wake {
		t.Fatalf("release with concurrent work: wake=%t err=%v", wake, err)
	}
	next := discard("next")
	if err := queue.FinishIdle(ctx, old); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("stale cleanup: %v", err)
	}
	if err := queue.Verify(ctx, next); err != nil {
		t.Fatal(err)
	}
	// If the durable read failed, leave a probe but no job for the empty queue.
	if wake, err := queue.Relinquish(ctx, next, false); err != nil || wake || !isInRecoveryIndex(ctx, t, client, queue, key) {
		t.Fatalf("unconfirmed release: wake=%t err=%v", wake, err)
	}
}

func TestTurnRecoveryRequiresDueIndexAndScopedOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	opts := store.RecoveryClaimOptions{Now: now, ClaimTTL: time.Second}
	if missing, claimErr := queue.ClaimDueRecovery(ctx, key, opts); claimErr != nil || !missing.Skipped || missing.Claim != nil || isInRecoveryIndex(ctx, t, client, queue, key) {
		t.Fatalf("claim without an index entry = (%+v, %v)", missing, claimErr)
	}
	makeRecoveryEntryDueNow(ctx, t, client, queue, key, now)
	first, err := queue.ClaimDueRecovery(ctx, key, opts)
	if err != nil || first.Claim == nil || first.Claim.Version != 0 || first.Claim.ExpectedDeadlineMS != now.Add(time.Second).UnixMilli() {
		t.Fatalf("due claim = (%+v, %v)", first, err)
	}
	verify := func(claim store.RecoveryClaim, want bool) {
		t.Helper()
		if got, verifyErr := queue.VerifyRecoveryClaim(ctx, claim); verifyErr != nil || got != want {
			t.Fatalf("VerifyRecoveryClaim = (%t, %v), want %t", got, verifyErr, want)
		}
	}
	verify(*first.Claim, true)
	stale := *first.Claim
	stale.Token = uuid.NewV4().String()
	verify(stale, false)
	stale = *first.Claim
	stale.ExpectedDeadlineMS++
	verify(stale, false)
	stale = *first.Claim
	stale.Now = time.UnixMilli(first.Claim.ExpectedDeadlineMS)
	verify(stale, false)
	if res, applyErr := queue.ApplyRecoveryClaim(ctx, stale, store.RecoveryDecision{Action: store.RecoveryActionRemove}); applyErr != nil || !res.Stale {
		t.Fatalf("apply at exclusive deadline = (%+v, %v)", res, applyErr)
	}
	if other, claimErr := queue.ClaimDueRecovery(ctx, key, opts); claimErr != nil || !other.Skipped || other.Claim != nil {
		t.Fatalf("duplicate claim = (%+v, %v)", other, claimErr)
	}
	if err = raw.Do(ctx, raw.B().Set().Key(base+":lease").Value("worker").ExSeconds(30).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	verify(*first.Claim, false)
	if err = raw.Do(ctx, raw.B().Del().Key(base+":lease").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	system := store.TurnControl{Scope: store.ScopeSystem, MessageID: "same", Payload: `{}`}
	decision := store.RecoveryDecision{Action: store.RecoveryActionWake, EnqueueControl: &system}
	applied, applyErr := queue.ApplyRecoveryClaim(ctx, *first.Claim, decision)
	if applyErr != nil || !applied.Wake || applied.Delay != store.DefaultRecoveryBaseBackoff {
		t.Fatalf("apply recovery = (%+v, %v)", applied, applyErr)
	}
	verify(*first.Claim, false)
	// A surviving system receipt alone cannot carry a wake after list eviction.
	if err = raw.Do(ctx, raw.B().Del().Key(base+":controls").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	retryAt := now.Add(applied.Delay)
	retry, err := queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: retryAt})
	if err != nil || retry.Claim == nil || len(retry.Claim.Pending) != 0 {
		t.Fatalf("claim after queue eviction = (%+v, %v)", retry, err)
	}
	requeued, err := queue.ApplyRecoveryClaim(ctx, *retry.Claim, decision)
	if err != nil || !requeued.Wake || requeued.Attempts != 2 {
		t.Fatalf("recovery after eviction = (%+v, %v)", requeued, err)
	}
	duplicate, err := queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: retryAt.Add(requeued.Delay)})
	if err != nil || duplicate.Claim == nil || len(duplicate.Claim.Pending) != 1 {
		t.Fatalf("expected exactly one restored control: (%+v, %v)", duplicate, err)
	}
	if res, applyErr := queue.ApplyRecoveryClaim(ctx, *duplicate.Claim, decision); applyErr != nil || !res.Wake {
		t.Fatalf("repeat wake = (%+v, %v)", res, applyErr)
	}
	if after, inspectErr := queue.Inspect(ctx, key); inspectErr != nil || !slices.Equal(after.Pending, duplicate.Claim.Pending) {
		t.Fatalf("repeated wake changed the pending delivery: (%+v, %v)", after, inspectErr)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire = (%t, %v)", ok, err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, queue, key, now)
	if res, claimErr := queue.ClaimDueRecovery(ctx, key, opts); claimErr != nil || !res.LeaseActive || res.Claim != nil {
		t.Fatalf("claim during lease = (%+v, %v)", res, claimErr)
	}
	if _, err = queue.AckAndInspect(ctx, lease, inspectedControl(t, queue, lease, 0, system.MessageID), -1); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	clientControl := store.TurnControl{MessageID: system.MessageID, ExpectedTurnClock: 1, Payload: `{"text":"client"}`}
	if _, err = queue.AdmitControl(ctx, key, system.MessageID, clientControl); err != nil {
		t.Fatal(err)
	}
	if receipt, checkErr := queue.CheckAdmission(ctx, key, clientControl); checkErr != nil || !receipt.Admitted || receipt.Consumed {
		t.Fatalf("client admission collided with system: (%+v, %v)", receipt, checkErr)
	}
	if err = queue.Cancel(ctx, key, system.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, queue, key, now)
	hot, err := queue.ClaimDueRecovery(ctx, key, opts)
	if err != nil || hot.Claim == nil || hot.Claim.CurrentScope != store.ScopeSystem || hot.Claim.Cancel == nil || hot.Claim.Cancel.TargetScope != store.ScopeSystem || len(hot.Claim.Pending) != 1 || hot.Claim.Pending[0].Scope != store.ScopeClient {
		t.Fatalf("retained scope = (%+v, %v)", hot, err)
	}
	lease, ok, err = queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("takeover = (%t, %v)", ok, err)
	}
	verify(*hot.Claim, false)
	if _, err = queue.Finish(ctx, lease, clientControl, store.TurnResult{}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("client finish on system owner: %v", err)
	}
	if more, finishErr := queue.Finish(ctx, lease, system, store.TurnResult{Clock: 1}); finishErr != nil || !more {
		t.Fatalf("system finish = (%t, %v)", more, finishErr)
	}
	if page, readErr := queue.Read(ctx, key, clientControl.MessageID, ""); readErr != nil || page.Result != nil {
		t.Fatalf("system result escaped into client receipt: (%+v, %v)", page, readErr)
	}
}

func TestTurnStoreClusterHashTagsAndActiveSessions(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tenant := uuid.NewV7()
	slots := make(map[uint16]struct{})
	ids := make([]uuid.UUID, 8)
	for i := range ids {
		sid := public.NewSessionID()
		ids[i] = sid.UUID()
		key := store.TurnKey{TenantID: tenant, SessionID: sid}
		base, keyErr := queue.StateKey(key)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		recoveryKey, recErr := queue.RecoveryKey(store.RecoveryBucketFor(key))
		if recErr != nil {
			t.Fatal(recErr)
		}
		slot := redisClusterSlot(base)
		slots[slot] = struct{}{}
		for _, derived := range []string{
			base + ":lease",
			base + ":controls",
			base + ":receipt:msg-1",
			base + ":system-receipt:msg-1",
			base + ":stream:msg-1",
			recoveryKey,
		} {
			if got := redisClusterSlot(derived); got != slot {
				t.Fatalf("key %q slot = %d, want same slot %d as %q", derived, got, slot, base)
			}
		}
	}
	if len(slots) < 4 {
		t.Fatalf("expected 256-bucket hash tags to distribute across Redis Cluster slots, got only %d distinct slots", len(slots))
	}

	// Session 0: queued (controls non-empty).
	k0 := store.TurnKey{TenantID: tenant, SessionID: public.SessionIDFromUUID(ids[0])}
	if _, err = queue.AdmitControl(ctx, k0, "", store.TurnControl{MessageID: "m0", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	// Session 1: acknowledged (current set, controls empty).
	k1 := store.TurnKey{TenantID: tenant, SessionID: public.SessionIDFromUUID(ids[1])}
	if _, err = queue.AdmitControl(ctx, k1, "", store.TurnControl{MessageID: "m1", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	l1, ok, err := queue.Acquire(ctx, k1)
	if err != nil || !ok {
		t.Fatalf("acquire k1: ok=%t err=%v", ok, err)
	}
	if _, err = queue.AckAndInspect(ctx, l1, inspectedControl(t, queue, l1, 0, "m1"), -1); err != nil {
		t.Fatal(err)
	}
	// Verify real key layout exists under the v2 bucket hash tag in Redis and that the
	// shared bucket recovery ZSET never receives a TTL.
	base1, err := queue.StateKey(k1)
	if err != nil {
		t.Fatal(err)
	}
	exists, err := raw.Do(ctx, raw.B().Exists().Key(base1).Build()).AsInt64()
	if err != nil || exists != 1 {
		t.Fatalf("expected state key %q to exist, exists=%d err=%v", base1, exists, err)
	}
	recKey1, err := queue.RecoveryKey(store.RecoveryBucketFor(k1))
	if err != nil {
		t.Fatal(err)
	}
	recTTL, err := raw.Do(ctx, raw.B().Ttl().Key(recKey1).Build()).AsInt64()
	if err != nil || recTTL != -1 {
		t.Fatalf("TTL(%s) = (%d, %v), want (-1, nil) so bucket recovery ZSET stays persistent", recKey1, recTTL, err)
	}

	active, err := queue.ActiveSessions(ctx, tenant, ids[:4])
	if err != nil {
		t.Fatal(err)
	}
	if !active[ids[0]] || !active[ids[1]] || active[ids[2]] || active[ids[3]] {
		t.Fatalf("ActiveSessions mismatch: %+v", active)
	}
}

func TestTurnStoreStreamCapQueueCapAndFiniteTTLs(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	assertFiniteTTL := func(redisKey string, minSec, maxSec int64) {
		t.Helper()
		ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(redisKey).Build()).AsInt64()
		if ttlErr != nil {
			t.Fatalf("TTL(%s): %v", redisKey, ttlErr)
		}
		if ttl < minSec || ttl > maxSec {
			t.Fatalf("TTL(%s) = %d, want in [%d, %d] (must never be -1)", redisKey, ttl, minSec, maxSec)
		}
	}

	if _, err = queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "owner", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	assertFiniteTTL(base, 1, 7200)
	assertFiniteTTL(base+":controls", 1, 7200)
	assertFiniteTTL(base+":receipt:owner", 1, 7200)

	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	assertFiniteTTL(base+":lease", 1, 20)
	assertFiniteTTL(base, 1, 7200)

	if _, err = queue.AckAndInspect(ctx, lease, inspectedControl(t, queue, lease, 0, "owner"), -1); err != nil {
		t.Fatal(err)
	}
	if err = queue.Renew(ctx, lease); err != nil {
		t.Fatal(err)
	}
	assertFiniteTTL(base, 1, 7200)
	assertFiniteTTL(base+":receipt:owner", 1, 7200)

	// 1. Control queue cap (64 pending controls max); idempotent retries still succeed while full.
	for i := range 64 {
		c := store.TurnControl{MessageID: "q-" + strconv.Itoa(i), ExpectedTurnClock: 1, Payload: `{"i":` + strconv.Itoa(i) + `}`}
		if _, err = queue.AdmitControl(ctx, key, "owner", c); err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
	}
	assertFiniteTTL(base+":controls", 1, 7200)
	if _, err = queue.AdmitControl(ctx, key, "owner", store.TurnControl{MessageID: "q-overflow", ExpectedTurnClock: 1, Payload: `{}`}); !errors.Is(err, store.ErrTurnQueueFull) {
		t.Fatalf("65th control err = %v, want ErrTurnQueueFull", err)
	}
	if _, err = queue.AdmitControl(ctx, key, "owner", store.TurnControl{MessageID: "q-0", ExpectedTurnClock: 1, Payload: `{"i":0}`}); err != nil {
		t.Fatalf("idempotent retry while full failed: %v", err)
	}
	// Drain queued controls via Join and verify alias retains > 7200s TTL even after Cancel.
	for i := range 64 {
		if err = queue.Join(ctx, lease, inspectedControl(t, queue, lease, 0, "q-"+strconv.Itoa(i))); err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
	}
	assertFiniteTTL(base+":receipt:q-0", 7201, 86400)

	// 2. Stream MAXLEN ~ 4096 caps unbounded stream growth and keeps finite TTL on stream/state/receipt.
	const totalFrames = 4600
	for i := range totalFrames {
		if err = queue.Append(ctx, lease, "owner", `{"n":`+strconv.Itoa(i)+`}`); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	streamLen, err := raw.Do(ctx, raw.B().Xlen().Key(base+":stream:owner").Build()).AsInt64()
	if err != nil {
		t.Fatal(err)
	}
	if streamLen >= totalFrames || streamLen < 4096 || streamLen > 4300 {
		t.Fatalf("stream XLEN = %d after %d appends, want approximate MAXLEN ~ 4096", streamLen, totalFrames)
	}
	assertFiniteTTL(base+":stream:owner", 1, 7200)
	assertFiniteTTL(base, 1, 7200)
	assertFiniteTTL(base+":receipt:owner", 1, 7200)

	// A fresh standalone seal can be released if no transaction was started.
	if _, fresh, sealErr := queue.SealStandaloneWrite(ctx, lease); sealErr != nil || !fresh {
		t.Fatalf("first seal: fresh=%t err=%v", fresh, sealErr)
	}
	if err = queue.UnsealClose(ctx, lease); err != nil {
		t.Fatalf("unseal before any write: %v", err)
	}

	// 3. SealForClose blocks late Cancel and AdmitControl; closing survives Relinquish and Acquire
	// until the successor explicitly unseals after claiming PG ownership; Finish converges TTL to <= 600s.
	if _, err = queue.SealForClose(ctx, lease, store.CancelCommand{}, false); err != nil {
		t.Fatal(err)
	}
	if err = queue.Cancel(ctx, key, "owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("Cancel after SealForClose err = %v, want ErrTurnConflict", err)
	}
	if _, err = queue.AdmitControl(ctx, key, "owner", store.TurnControl{MessageID: "late", ExpectedTurnClock: 1, Payload: `{}`}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("AdmitControl after SealForClose err = %v, want ErrTurnConflict", err)
	}
	if wake, relErr := queue.Relinquish(ctx, lease, true); relErr != nil || !wake {
		t.Fatalf("Relinquish(shutdown=true) = (%t, %v), want (true, nil)", wake, relErr)
	}
	assertFiniteTTL(base, 1, 7200)
	if err = queue.Cancel(ctx, key, "q-0", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("Cancel after Relinquish of sealed turn err = %v, want ErrTurnConflict", err)
	}

	lease2, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("re-acquire: ok=%t err=%v", ok, err)
	}
	if _, fresh, sealErr := queue.SealStandaloneWrite(ctx, lease2); sealErr != nil || fresh {
		t.Fatalf("inherited seal: fresh=%t err=%v", fresh, sealErr)
	}
	if unsealErr := queue.UnsealClose(ctx, lease); !errors.Is(unsealErr, store.ErrTurnLeaseLost) {
		t.Fatalf("stale lease unsealed a successor's turn: %v", unsealErr)
	}
	if err = queue.Cancel(ctx, key, "q-0", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("Cancel after Acquire before UnsealClose err = %v, want ErrTurnConflict", err)
	}
	if err = queue.UnsealClose(ctx, lease2); err != nil {
		t.Fatalf("UnsealClose: %v", err)
	}
	if err = queue.Cancel(ctx, key, "q-0", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatalf("Cancel via joined alias after UnsealClose: %v", err)
	}
	if _, fresh, sealErr := queue.SealStandaloneWrite(ctx, lease2); sealErr != nil || fresh {
		t.Fatalf("seal after cancellation: fresh=%t err=%v", fresh, sealErr)
	}
	assertFiniteTTL(base+":receipt:q-0", 7201, 86400)

	if more, finishErr := queue.Finish(ctx, lease2, store.TurnControl{MessageID: "owner"}, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("Finish = (%t, %v), want (false, nil)", more, finishErr)
	}
	assertFiniteTTL(base, 1, 600)
	assertFiniteTTL(base+":stream:owner", 1, 600)
	assertFiniteTTL(base+":receipt:owner", 1, 600)

	// 4. Underlying Redis failures map to apperr.KindDependency + public.CodeStoreFailed.
	if err = client.Close(); err != nil {
		t.Fatal(err)
	}
	_, inspectErr := queue.Inspect(ctx, key)
	if ae, ok := errors.AsType[*apperr.Error](inspectErr); !ok || ae.Kind != apperr.KindDependency || ae.Code != public.CodeStoreFailed {
		t.Fatalf("closed Redis Inspect err = %v, want KindDependency/%s", inspectErr, public.CodeStoreFailed)
	}
	_, activeErr := queue.ActiveSessions(ctx, key.TenantID, []uuid.UUID{key.SessionID.UUID()})
	if ae, ok := errors.AsType[*apperr.Error](activeErr); !ok || ae.Kind != apperr.KindDependency || ae.Code != public.CodeStoreFailed {
		t.Fatalf("closed Redis ActiveSessions err = %v, want KindDependency/%s", activeErr, public.CodeStoreFailed)
	}
}

func TestTurnStoreRenewRefreshesReceiptsAndExpiredReceiptStillSettles(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "owner", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, inspectedControl(t, queue, lease, 0, "owner"), -1); err != nil {
		t.Fatal(err)
	}
	if err = queue.Append(ctx, lease, "owner", `{"request":1,"text":"hi"}`); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.AdmitControl(ctx, key, "owner", store.TurnControl{MessageID: "queued", ExpectedTurnClock: 1, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}

	// Simulate approaching backstop expiry on receipts and active stream while lease is renewed.
	for _, k := range []string{base + ":receipt:owner", base + ":stream:owner", base + ":receipt:queued"} {
		if err = raw.Do(ctx, raw.B().Expire().Key(k).Seconds(60).Build()).Error(); err != nil {
			t.Fatalf("expire %s: %v", k, err)
		}
	}
	if err = queue.Renew(ctx, lease, "owner", "queued"); err != nil {
		t.Fatalf("Renew with active IDs: %v", err)
	}
	for _, k := range []string{base, base + ":controls", base + ":receipt:owner", base + ":stream:owner", base + ":receipt:queued"} {
		ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(k).Build()).AsInt64()
		if ttlErr != nil || ttl <= 7000 || ttl > 7200 {
			t.Fatalf("TTL(%s) after Renew = (%d, %v), want in (7000, 7200]", k, ttl, ttlErr)
		}
	}

	// Even if a receipt expired before worker takeover, Consume and Finish still settle without wedging current.
	if err = raw.Do(ctx, raw.B().Del().Key(base+":receipt:queued", base+":receipt:owner").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.Consume(ctx, lease, inspectedControl(t, queue, lease, 0, "queued"), store.TurnResult{}); err != nil {
		t.Fatalf("Consume after receipt expiry: %v", err)
	}
	if more, finishErr := queue.Finish(ctx, lease, store.TurnControl{MessageID: "owner"}, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("Finish after receipt expiry = (%t, %v), want (false, nil)", more, finishErr)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.Active() {
		t.Fatalf("post-Finish view = (%+v, %v), want idle", view, err)
	}
}

func TestTurnStoreStreamTrimmedOffsetReturnsNotFound(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}

	if _, err := queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "owner", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, inspectedControl(t, queue, lease, 0, "owner"), -1); err != nil {
		t.Fatal(err)
	}

	for i := range 20 {
		if err = queue.Append(ctx, lease, "owner", `{"n":`+strconv.Itoa(i)+`}`); err != nil {
			t.Fatal(err)
		}
	}
	earlyPage, err := queue.Read(ctx, key, "owner", "")
	if err != nil || len(earlyPage.Frames) < 10 {
		t.Fatalf("early Read = (%d frames, %v)", len(earlyPage.Frames), err)
	}
	trimmedOffset := earlyPage.Frames[5].Offset

	for i := 20; i < 4600; i++ {
		if err = queue.Append(ctx, lease, "owner", `{"n":`+strconv.Itoa(i)+`}`); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	// Reconnecting with a trimmed offset must report NotFound to force a history refresh instead of silently skipping deltas.
	if _, err = queue.Read(ctx, key, "owner", trimmedOffset); err == nil {
		t.Fatalf("Read(trimmedOffset=%q) succeeded, want NotFound gap detection", trimmedOffset)
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindNotFound || ae.Code != public.CodeSessionNotFound {
		t.Fatalf("Read(trimmedOffset) err = %v, want KindNotFound/%s", err, public.CodeSessionNotFound)
	}

	// An offset still inside the retained MAXLEN window resumes seamlessly.
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	streamKey := base + ":stream:owner"
	tail, err := raw.Do(ctx, raw.B().Xrevrange().Key(streamKey).End("+").Start("-").Count(5).Build()).AsXRange()
	if err != nil || len(tail) != 5 {
		t.Fatalf("XREVRANGE tail = (%d, %v)", len(tail), err)
	}
	inWindowOffset := tail[4].ID
	resumed, err := queue.Read(ctx, key, "owner", inWindowOffset)
	if err != nil || len(resumed.Frames) != 4 {
		t.Fatalf("Read(inWindowOffset=%q) = (%d frames, %v), want 4 frames", inWindowOffset, len(resumed.Frames), err)
	}
}

func eventControl(t *testing.T) store.TurnControl {
	t.Helper()
	event, err := turncontrol.NewEventReadyControl("inst1", "terminal:term:exited", "")
	if err != nil {
		t.Fatal(err)
	}
	ctrl, _, err := turncontrol.EncodeSystemControl(event)
	if err != nil {
		t.Fatal(err)
	}
	return ctrl
}

func TestCancellationFenceSurvivesRedisExpiryAndTakeover(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	cancelReason := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}
	stateKey, err := queue.StateKey(key)
	if err != nil {
		t.Fatalf("StateKey: %v", err)
	}

	stop := func(target store.TurnTarget, auth store.TurnCancelAuth, want error) {
		t.Helper()
		id := "target:" + strconv.FormatInt(target.RevertClock, 10) + ":" + strconv.FormatInt(target.TurnClock, 10)
		if stopErr := queue.CancelTurn(ctx, key, target, auth, id, cancelReason); !errors.Is(stopErr, want) {
			t.Fatalf("stop %+v with %+v: %v, want %v", target, auth, stopErr, want)
		}
		if want != nil {
			if v, readErr := queue.Inspect(ctx, key); readErr != nil || v.Cancel != nil {
				t.Fatalf("rejected stop changed state: %+v %v", v, readErr)
			}
			if saved, readErr := raw.Do(ctx, raw.B().Hexists().Key(stateKey).Field("cancel").Build()).AsInt64(); readErr != nil || saved != 0 {
				t.Fatalf("rejected stop persisted a reason: %d %v", saved, readErr)
			}
		}
	}
	evtCtrl := eventControl(t)
	if _, err = queue.AdmitSystemControl(ctx, key, evtCtrl); err != nil {
		t.Fatalf("AdmitSystemControl: %v", err)
	}
	if !isInRecoveryIndex(ctx, t, client, queue, key) {
		t.Fatal("system admission missing from recovery index")
	}
	// Only the control and receipt survive. The primary interval still applies
	// before the internal owner has acknowledged its wakeup.
	if err = raw.Do(ctx, raw.B().Del().Key(stateKey).Build()).Error(); err != nil {
		t.Fatalf("delete state key: %v", err)
	}

	system := store.TurnCancelAuth{TurnOpen: true, IsSystemTurn: true, OriginTurnClock: 5, CurrentTurnClock: 6}
	for _, clock := range []int64{1, 4, 7} {
		stop(store.TurnTarget{TurnClock: clock}, system, store.ErrTurnConflict)
	}
	missing := system
	missing.OriginTurnClock = 0
	stop(store.TurnTarget{TurnClock: 6}, missing, store.ErrTurnConflict)
	stop(store.TurnTarget{TurnClock: 5}, system, nil)
	stop(store.TurnTarget{TurnClock: 5}, system, nil)
	if v, readErr := queue.Inspect(ctx, key); readErr != nil || v.Cancel == nil || v.ActiveTarget != nil {
		t.Fatalf("stop supplied an unpublished execution clock: %+v %v", v, readErr)
	}

	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Acquire: ok=%t err=%v", ok, err)
	}
	ownerID := store.NewInternalOwnerID()
	head := inspectedControl(t, queue, lease, 0, evtCtrl.MessageID)
	for _, origin := range []int64{0, 7, 5, 5} {
		err = queue.AckInternal(ctx, lease, head, ownerID, store.InternalTurnTarget{OriginTurnClock: origin, TurnClock: 6})
		if (origin == 5 && err != nil) || (origin != 5 && !errors.Is(err, store.ErrTurnConflict)) {
			t.Fatalf("ack origin %d: %v", origin, err)
		}
	}
	if wake, admitErr := queue.AdmitSystemControl(ctx, key, evtCtrl); admitErr != nil || wake {
		t.Fatalf("acknowledged wakeup was redelivered: %t %v", wake, admitErr)
	}
	if handoff, releaseErr := queue.Relinquish(ctx, lease, true); releaseErr != nil || !handoff {
		t.Fatalf("handoff: %t %v", handoff, releaseErr)
	}
	claim, err := queue.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil || claim.Claim.CurrentScope != store.ScopeSystem || claim.Claim.Current != ownerID ||
		claim.Claim.Cancel == nil || claim.Claim.Cancel.Target == nil || claim.Claim.Cancel.Target.TurnClock != 5 {
		t.Fatalf("watchdog lost the system owner or stop: %+v %v", claim, err)
	}
	next, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("reacquire: %t %v", ok, err)
	}
	if err = queue.SetTurnClock(ctx, lease, store.InternalTurnTarget{OriginTurnClock: 5, TurnClock: 7}); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("expired owner changed the turn clock: %v", err)
	}
	lease = next
	active := store.InternalTurnTarget{OriginTurnClock: 5, TurnClock: 7}
	if err = queue.SetTurnClock(ctx, lease, active); err != nil {
		t.Fatal(err)
	}
	if v, readErr := queue.Inspect(ctx, key); readErr != nil || v.MessageID != ownerID || v.Cancel == nil || v.Cancel.Target == nil || v.Cancel.Target.TurnClock != 5 ||
		v.ActiveTarget == nil || *v.ActiveTarget != active {
		t.Fatalf("takeover lost origin stop: %+v %v", v, readErr)
	}
	sealed, sealErr := queue.SealForClose(ctx, lease, store.CancelCommand{}, false)
	if sealErr != nil || sealed.ActiveTarget == nil || *sealed.ActiveTarget != active || sealed.Cancel == nil ||
		sealed.Cancel.Target == nil || sealed.Cancel.Target.TurnClock != 5 {
		t.Fatalf("seal lost the active interval or accepted stop: %+v %v", sealed, sealErr)
	}
	owner := store.TurnControl{Scope: store.ScopeSystem, MessageID: ownerID}
	if more, finishErr := queue.Finish(ctx, lease, owner, store.TurnResult{RevertClock: 0, Clock: 7}); finishErr != nil || more {
		t.Fatalf("Finish internal owner: more=%t err=%v", more, finishErr)
	}
	if v, readErr := queue.Inspect(ctx, key); readErr != nil || v.ActiveTarget != nil {
		t.Fatalf("settled clock leaked into the active target: %+v %v", v, readErr)
	}

	// Subsequent user turn 8 must reject stale targets 5, 6, and 7.
	userMsg := uuid.NewV7().String()
	if _, err = queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: userMsg, ExpectedTurnClock: 7, Payload: `{"text":"next"}`}); err != nil {
		t.Fatalf("AdmitControl user turn 8: %v", err)
	}
	lease8, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Acquire user turn 8: ok=%t err=%v", ok, err)
	}
	acked, ackErr := queue.AckAndInspect(ctx, lease8, inspectedControl(t, queue, lease8, 0, userMsg), -1, store.TurnTarget{RevertClock: 0, TurnClock: 8})
	if ackErr != nil || acked.ActiveTarget == nil || *acked.ActiveTarget != (store.InternalTurnTarget{OriginTurnClock: 8, TurnClock: 8}) {
		t.Fatalf("AckAndInspect user turn 8: %+v %v", acked, ackErr)
	}
	auth := store.TurnCancelAuth{ObservedCurrent: userMsg, TurnOpen: true, OriginTurnClock: 8, CurrentTurnClock: 8}
	for _, stale := range []int64{5, 6, 7} {
		stop(store.TurnTarget{TurnClock: stale}, auth, store.ErrTurnConflict)
	}
	target := store.TurnTarget{TurnClock: 8}
	for _, observed := range []string{"", uuid.NewV7().String()} {
		other := auth
		other.ObservedCurrent = observed
		stop(target, other, store.ErrTurnConflict)
	}
	stop(store.TurnTarget{RevertClock: 1, TurnClock: 8}, auth, store.ErrTurnConflict)
	stop(target, auth, nil)
	if err = queue.SetTurnClock(ctx, lease8, store.InternalTurnTarget{TurnClock: 9}); err != nil {
		t.Fatal(err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.Cancel == nil || view.Cancel.MessageID != userMsg || view.Cancel.TargetMessageID != userMsg ||
		view.Cancel.TargetScope != store.ScopeClient || view.Cancel.Target == nil || *view.Cancel.Target != target {
		t.Fatalf("takeover changed accepted target: %+v %v", view.Cancel, err)
	}
	if _, err = queue.Finish(ctx, lease8, store.TurnControl{MessageID: userMsg}, store.TurnResult{Clock: 9}); err != nil {
		t.Fatal(err)
	}
	if bound, readErr := raw.Do(ctx, raw.B().Hexists().Key(stateKey).Field("cancel_target").Build()).AsInt64(); readErr != nil || bound != 0 {
		t.Fatalf("message binding survived finish: %d %v", bound, readErr)
	}
}

func TestTurnSnapshotRequiresCompletePublishedClocks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err := queue.AdmitSystemControl(ctx, key, eventControl(t)); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	// A runner can publish the PG interval before acknowledging the delivery.
	target := store.InternalTurnTarget{RevertClock: 3, OriginTurnClock: 1 << 53, TurnClock: 1<<53 + 1}
	if err = queue.SetTurnClock(ctx, lease, target); err != nil {
		t.Fatal(err)
	}
	view, err := queue.Inspect(ctx, key)
	if err != nil || view.ActiveTarget == nil || *view.ActiveTarget != target || view.MessageID != "" ||
		len(view.Pending) != 1 || view.Pending[0].Scope != store.ScopeSystem || view.Pending[0].Corrupted {
		t.Fatalf("unacknowledged delivery lost its interval: %+v %v", view, err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateKey, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hdel().Key(stateKey).Field("origin_turn_clock").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if partial, readErr := queue.Inspect(ctx, key); readErr == nil || partial.ActiveTarget != nil {
		t.Fatalf("accepted incomplete interval: %+v %v", partial, readErr)
	}
}

func TestSystemControlDeferralIsReversibleUntilConsumption(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	admitAndAcquire := func(ctrl store.TurnControl) (store.TurnLease, store.TurnControl) {
		t.Helper()
		for i := range 2 {
			if wake, err := queue.AdmitSystemControl(ctx, key, ctrl); err != nil || !wake {
				t.Fatalf("AdmitSystemControl(%s): wake=%t err=%v", ctrl.MessageID, wake, err)
			}
			view, err := queue.Inspect(ctx, key)
			if err != nil || len(view.Pending) != 1 || view.Pending[0].Raw == "" || view.Pending[0].Scope != store.ScopeSystem {
				t.Fatalf("system admission: %+v %v", view, err)
			}
			if i == 0 {
				ctrl.Raw, ctrl.Version = view.Pending[0].Raw, view.Version
			}
			if !slices.Equal(view.Pending, []store.TurnControl{ctrl}) {
				t.Fatalf("duplicate admission: %+v %v", view, err)
			}
		}
		lease, ok, err := queue.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("Acquire(%s): ok=%t err=%v", ctrl.MessageID, ok, err)
		}
		return lease, ctrl
	}

	ctrl := eventControl(t)
	lease, head := admitAndAcquire(ctrl)
	reject := func(control store.TurnControl, current string) {
		t.Helper()
		before, readErr := queue.Inspect(ctx, key)
		if readErr != nil || before.Version != head.Version || len(before.Pending) != 1 {
			t.Fatalf("unexpected queue before defer: %+v %v", before, readErr)
		}
		// Receipt damage may change the corruption flag, not the queued delivery.
		want := head
		want.Corrupted = before.Pending[0].Corrupted
		if before.Pending[0] != want {
			t.Fatalf("unexpected delivery before defer: %+v, want %+v", before.Pending[0], want)
		}
		if _, err := queue.DeferSystemControl(ctx, lease, store.DeferSystemControlParams{Control: control, ExpectedCurrent: current}); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("invalid defer %+v for owner %q: %v", control, current, err)
		}
		if v, err := queue.Inspect(ctx, key); err != nil || !v.Running || v.Version != before.Version || !slices.Equal(v.Pending, before.Pending) {
			t.Fatalf("conflict changed lease or head: %+v %v", v, err)
		}
	}
	reject(store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"customer"}`}, "")
	reject(head, "other")
	raw, rawErr := client.Raw(ctx)
	if rawErr != nil {
		t.Fatal(rawErr)
	}
	stateKey, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	receipt := stateKey + ":system-receipt:" + ctrl.MessageID
	view, err := queue.Inspect(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Expire().Key(receipt).Seconds(60).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.RenewSnapshot(ctx, lease, view); err != nil {
		t.Fatal(err)
	}
	if ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(receipt).Build()).AsInt64(); ttlErr != nil || ttl <= 7000 || ttl > 7200 {
		t.Fatalf("system receipt TTL after heartbeat: %d %v", ttl, ttlErr)
	}
	for _, field := range []string{"clock", "alias", "digest"} {
		if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue(field, "conflict").Build()).Error(); err != nil {
			t.Fatal(err)
		}
		reject(head, "")
		if err = raw.Do(ctx, raw.B().Hdel().Key(receipt).Field(field).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	reject(head, "") // A partial receipt is not an evicted receipt.
	if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", "replacement").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	reject(head, "")
	if n, evictErr := raw.Do(ctx, raw.B().Del().Key(receipt).Build()).AsInt64(); evictErr != nil || n != 1 {
		t.Fatalf("evict receipt: %d %v", n, evictErr)
	}
	wrong := head
	wrong.Payload += " "
	wrong.Raw += " "
	reject(wrong, "")
	deferIdle := func(l store.TurnLease, control store.TurnControl) {
		t.Helper()
		if r, deferErr := queue.DeferSystemControl(ctx, l, store.DeferSystemControlParams{Control: control}); deferErr != nil || r.MoreWork || r.CancelPending {
			t.Fatalf("idle defer: %+v %v", r, deferErr)
		}
		if v, inspectErr := queue.Inspect(ctx, key); inspectErr != nil || v.Active() || v.Running || len(v.Pending) != 0 {
			t.Fatalf("deferred head not idle: %+v %v", v, inspectErr)
		}
		if a, admissionErr := queue.CheckAdmission(ctx, key, control); admissionErr != nil || a.Admitted || a.Consumed {
			t.Fatalf("defer kept a receipt: %+v %v", a, admissionErr)
		}
	}
	deferIdle(lease, head)
	replacementLease, replacement := admitAndAcquire(ctrl)
	if err = raw.Do(ctx, raw.B().Expire().Key(receipt).Seconds(60).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = queue.RenewSnapshot(ctx, replacementLease, view); err != nil {
		t.Fatal(err)
	}
	if ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(receipt).Build()).AsInt64(); ttlErr != nil || ttl <= 0 || ttl > 60 {
		t.Fatalf("old snapshot refreshed a replacement receipt: %d %v", ttl, ttlErr)
	}
	deferIdle(replacementLease, replacement)
	for _, dynamic := range []bool{false, true} {
		timer, _, encodeErr := turncontrol.EncodeSystemControl(turncontrol.SystemControl{
			Kind: turncontrol.SystemKindAwaitTimeout, AwaitTimeout: &turncontrol.AwaitTimeoutControl{
				InstanceID: "timer-" + strconv.FormatBool(dynamic), Dynamic: dynamic,
			},
		})
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		l, entry := admitAndAcquire(timer)
		if dynamic {
			deferIdle(l, entry)
			l, entry = admitAndAcquire(timer)
		} else if _, deferErr := queue.DeferSystemControl(ctx, l, store.DeferSystemControlParams{Control: entry}); !errors.Is(deferErr, store.ErrTurnConflict) {
			t.Fatalf("deferred pure timer: %v", deferErr)
		}
		if _, releaseErr := queue.ReleaseSilent(ctx, l, entry, ""); releaseErr != nil {
			t.Fatal(releaseErr)
		}
		if wake, admitErr := queue.AdmitSystemControl(ctx, key, timer); admitErr != nil || wake {
			t.Fatalf("consumed timer reactivated: %t %v", wake, admitErr)
		}
	}

	// A cancel retains the lease; an active owner retains the customer suffix.
	lease2, head2 := admitAndAcquire(ctrl)
	if err = queue.CancelTurn(ctx, key, store.TurnTarget{TurnClock: 2}, store.TurnCancelAuth{
		OriginTurnClock: 2, CurrentTurnClock: 2,
	}, "target:0:2", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatalf("CancelTurn concurrent with defer: %v", err)
	}
	res2, err := queue.DeferSystemControl(ctx, lease2, store.DeferSystemControlParams{Control: head2})
	if err != nil || !res2.CancelPending || res2.MoreWork {
		t.Fatalf("DeferSystemControl with concurrent cancel = (%+v, %v)", res2, err)
	}
	view2, err := queue.Inspect(ctx, key)
	if err != nil || view2.Cancel == nil || view2.Cancel.Reason.Kind != domain.FailureKindCancelled ||
		view2.Cancel.StopID != "target:0:2" || !view2.Running || len(view2.Pending) != 0 {
		t.Fatalf("concurrent cancel or lease was lost during defer: view=%+v err=%v", view2, err)
	}

	if _, err = queue.FinishCancel(ctx, lease2, "target:0:2", store.TurnResult{Clock: 2}); err != nil {
		t.Fatalf("FinishCancel: %v", err)
	}
	ownerMsg := uuid.NewV7().String()
	if _, err = queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: ownerMsg, ExpectedTurnClock: 2, Payload: `{"text":"hi"}`}); err != nil {
		t.Fatalf("AdmitControl owner: %v", err)
	}
	lease4, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Acquire 4: ok=%t err=%v", ok, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease4, inspectedControl(t, queue, lease4, 0, ownerMsg), -1, store.TurnTarget{RevertClock: 0, TurnClock: 3}); err != nil {
		t.Fatalf("AckAndInspect owner: %v", err)
	}
	if _, err = queue.AdmitSystemControl(ctx, key, ctrl); err != nil {
		t.Fatalf("AdmitSystemControl behind active owner: %v", err)
	}
	stale := inspectedControl(t, queue, lease4, 0, ctrl.MessageID)
	followUp := store.TurnControl{Scope: store.ScopeClient, MessageID: uuid.NewV7().String(), ExpectedTurnClock: 3, Payload: `{"text":"follow"}`}
	if _, err = queue.AdmitControl(ctx, key, ownerMsg, followUp); err != nil {
		t.Fatalf("AdmitControl follow-up behind system control: %v", err)
	}
	if _, err = queue.DeferSystemControl(ctx, lease4, store.DeferSystemControlParams{Control: stale, ExpectedCurrent: ownerMsg}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("stale queue version accepted: %v", err)
	}
	followUp.Raw = inspectedControl(t, queue, lease4, 1, followUp.MessageID).Raw
	active := inspectedControl(t, queue, lease4, 0, ctrl.MessageID)
	followUp.Version = active.Version + 1
	resActive, err := queue.DeferSystemControl(ctx, lease4, store.DeferSystemControlParams{
		Control:         active,
		ExpectedCurrent: ownerMsg,
	})
	if err != nil || !resActive.MoreWork || resActive.CancelPending {
		t.Fatalf("DeferSystemControl active owner = (%+v, %v)", resActive, err)
	}
	viewActive, err := queue.Inspect(ctx, key)
	if err != nil || !viewActive.Running || viewActive.MessageID != ownerMsg || !slices.Equal(viewActive.Pending, []store.TurnControl{followUp}) {
		t.Fatalf("active owner post-defer view = (%+v, %v)", viewActive, err)
	}
}
