package integration_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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
	if err = queue.Ack(ctx, lease, "first"); err != nil {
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
		if err := queue.Join(ctx, lease, id); err != nil {
			t.Fatalf("join %s: %v", id, err)
		}
	}
	if more, err := queue.Finish(ctx, lease, "first", store.TurnResult{Clock: 4}); err != nil || more {
		t.Fatalf("finish: more=%v, err=%v", more, err)
	}
	if err := push("late", 4, view.MessageID); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("append after owner finished: %v", err)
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
		base := client.Key("agentsession:{" + tenant.String() + ":" + sid.String() + "}")
		slot := redisClusterSlot(base)
		slots[slot] = struct{}{}
		for _, derived := range []string{
			base + ":lease",
			base + ":controls",
			base + ":receipt:msg-1",
			base + ":stream:msg-1",
		} {
			if got := redisClusterSlot(derived); got != slot {
				t.Fatalf("key %q slot = %d, want same slot %d as %q", derived, got, slot, base)
			}
		}
	}
	if len(slots) < 4 {
		t.Fatalf("expected per-session hash tags to distribute across Redis Cluster slots, got only %d distinct slots", len(slots))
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
	if err = queue.Ack(ctx, l1, "m1"); err != nil {
		t.Fatal(err)
	}
	// Verify real key layout exists under the per-session hash tag in Redis.
	base1 := client.Key("agentsession:{" + tenant.String() + ":" + k1.SessionID.String() + "}")
	exists, err := raw.Do(ctx, raw.B().Exists().Key(base1).Build()).AsInt64()
	if err != nil || exists != 1 {
		t.Fatalf("expected state key %q to exist, exists=%d err=%v", base1, exists, err)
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
	base := client.Key("agentsession:{" + key.TenantID.String() + ":" + key.SessionID.String() + "}")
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

	if err = queue.Ack(ctx, lease, "owner"); err != nil {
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
		if err = queue.Join(ctx, lease, "q-"+strconv.Itoa(i)); err != nil {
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

	// 3. SealForClose blocks late Cancel and AdmitControl; closing survives Relinquish and Acquire
	// until the successor explicitly unseals after claiming PG ownership; Finish converges TTL to <= 600s.
	if err = queue.SealForClose(ctx, lease); err != nil {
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
	if err = queue.Cancel(ctx, key, "q-0", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("Cancel after Acquire before UnsealClose err = %v, want ErrTurnConflict", err)
	}
	if err = queue.UnsealClose(ctx, lease2); err != nil {
		t.Fatalf("UnsealClose: %v", err)
	}
	if err = queue.Cancel(ctx, key, "q-0", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatalf("Cancel via joined alias after UnsealClose: %v", err)
	}
	assertFiniteTTL(base+":receipt:q-0", 7201, 86400)

	if more, finishErr := queue.Finish(ctx, lease2, "owner", store.TurnResult{Clock: 1}); finishErr != nil || more {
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
	base := client.Key("agentsession:{" + key.TenantID.String() + ":" + key.SessionID.String() + "}")

	if _, err = queue.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "owner", ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	if err = queue.Ack(ctx, lease, "owner"); err != nil {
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
	if err = queue.Consume(ctx, lease, "queued", store.TurnResult{}); err != nil {
		t.Fatalf("Consume after receipt expiry: %v", err)
	}
	if more, finishErr := queue.Finish(ctx, lease, "owner", store.TurnResult{Clock: 1}); finishErr != nil || more {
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
	if err = queue.Ack(ctx, lease, "owner"); err != nil {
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
	streamKey := client.Key("agentsession:{"+key.TenantID.String()+":"+key.SessionID.String()+"}") + ":stream:owner"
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
