package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func redisClusterCRC16Slot(key string) uint16 {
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

func TestRecoveryBucketTagsCover256UniformDistinctSlots(t *testing.T) {
	t.Parallel()
	seenTags := make(map[string]int, RecoveryBucketCount)
	seenSlots := make(map[uint16]int, RecoveryBucketCount)

	for bucket := range RecoveryBucketCount {
		tag := RecoveryBucketTag(uint8(bucket))
		if tag == "" || strings.ContainsAny(tag, "{}: \t\r\n") {
			t.Fatalf("bucket %d has invalid tag %q", bucket, tag)
		}
		if prev, dup := seenTags[tag]; dup {
			t.Fatalf("duplicate tag %q at buckets %d and %d", tag, prev, bucket)
		}
		seenTags[tag] = bucket

		wantSlot := uint16(bucket * RecoverySlotStride)
		gotSlot := redisClusterCRC16Slot("memoh:agentsession:v2:{" + tag + "}:recovery")
		if gotSlot != wantSlot {
			t.Fatalf("bucket %d tag %q mapped to slot %d, want exact stride slot %d", bucket, tag, gotSlot, wantSlot)
		}
		if prev, dup := seenSlots[gotSlot]; dup {
			t.Fatalf("slot collision %d between buckets %d and %d", gotSlot, prev, bucket)
		}
		seenSlots[gotSlot] = bucket
	}
	if len(seenSlots) != RecoveryBucketCount {
		t.Fatalf("distinct slots = %d, want %d", len(seenSlots), RecoveryBucketCount)
	}

	// Verify deterministic bucket assignment spreads sessions across buckets.
	hit := make(map[uint8]struct{})
	tenant := uuid.NewV7()
	for range 2048 {
		key := TurnKey{TenantID: tenant, SessionID: public.NewSessionID()}
		b1 := RecoveryBucketFor(key)
		b2 := RecoveryBucketFor(key)
		if b1 != b2 {
			t.Fatalf("RecoveryBucketFor not deterministic: %d vs %d", b1, b2)
		}
		hit[b1] = struct{}{}
	}
	if len(hit) < 240 {
		t.Fatalf("expected broad distribution across 256 buckets, hit only %d", len(hit))
	}
}

// TestAllLuaScriptsPassRueidisClusterSlotCheck connects a real rueidis ModeCluster client
// (initialized with cmds.InitSlot) to an in-process RESP3 mock Cluster node and executes
// every TurnStore Lua script through rueidis's client-side multi-key slot enforcement.
func TestAllLuaScriptsPassRueidisClusterSlotCheck(t *testing.T) {
	t.Parallel()
	addr := startFakeClusterRESPServer(t)

	cfg := kernelredis.DefaultConfig()
	cfg.Mode = kernelredis.ModeCluster
	cfg.Addrs = []string{addr}
	cfg.KeyPrefix = "cluster-test:"
	client, err := kernelredis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open(ModeCluster): %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx := t.Context()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatalf("client.Raw(ModeCluster): %v", err)
	}

	ts := NewTurnStore(client)

	// Negative control: confirm rueidis ModeCluster genuinely panics on cross-slot Lua keys.
	crossSlotScript := rueidis.NewLuaScript(`return 1`)
	crossKeys := []string{
		ts.recoveryKey(0),
		ts.recoveryKey(1),
	}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = crossSlotScript.Exec(ctx, raw, crossKeys, nil)
	}()
	if !panicked {
		t.Fatal("expected rueidis ModeCluster to panic on cross-slot Lua keys; slot check not active")
	}

	// Positive verification: every multi-key Lua script in TurnStore must execute with zero panics
	// and all KEYS in the exact same CRC16 slot, with KEYS[1..4] = (state, lease, controls, recovery).
	allScripts := []struct {
		name     string
		script   *rueidis.Lua
		suffixes []string
	}{
		{name: "inspect", script: inspect},
		{name: "verifyDeliveries", script: verifyDeliveries, suffixes: []string{":receipt:m1", ":system-receipt:m1"}},
		{name: "admission", script: admission, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "enqueue", script: enqueue, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "enqueueSystem", script: enqueue, suffixes: []string{":system-receipt:m1"}},
		{name: "cancel", script: cancel, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "cancelTurn", script: cancelTurn},
		{name: "ack", script: ack, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "ackInternal", script: ackInternal, suffixes: []string{":system-receipt:m1"}},
		{name: "releaseSystem", script: releaseSystem, suffixes: []string{":system-receipt:m1"}},
		{name: "consume", script: consume, suffixes: []string{":receipt:m2", ":stream:m2"}},
		{name: "join", script: join, suffixes: []string{":receipt:m2", ":stream:m2"}},
		{name: "finish", script: finish, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "finishIndependent", script: finishIndependent, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "finishCancel", script: finishCancel},
		{name: "acquire", script: acquire},
		{name: "renew", script: renew, suffixes: renewSuffixes([]string{"m1", "m2"})},
		{name: "renewSnapshot", script: renew, suffixes: []string{":receipt:m1", ":stream:m1", ":system-receipt:m2"}},
		{name: "verify", script: verify},
		{name: "turnLease", script: turnLease},
		{name: "executionOriginLease", script: executionOriginLease},
		{name: "verifyRunning", script: verifyRunning},
		{name: "verifyDispatch", script: verifyDispatch},
		{name: "readStreamTail", script: readStreamTail, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "notify", script: notify},
		{name: "sealForClose", script: sealForClose},
		{name: "unsealClose", script: unsealClose},
		{name: "setTurnClock", script: setTurnClock},
		{name: "setPhase", script: setPhase},
		{name: "finishIdle", script: finishIdle},
		{name: "relinquish", script: relinquish},
		{name: "appendFrame", script: appendFrame, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "readFrames", script: readFrames, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "claimDueRecovery", script: claimDueRecovery},
		{name: "verifyRecoveryClaim", script: verifyRecoveryClaim},
		{name: "releaseStaleWake", script: releaseStaleWake},
		{name: "parkExecution", script: parkExecution, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "parkExecutionSystem", script: parkExecution, suffixes: []string{":system-receipt:sys:m1"}},
		{name: "reserveExecutionWait", script: reserveExecutionWait},
		{name: "releaseExecutionWait", script: releaseExecutionWait, suffixes: []string{":receipt:m1", ":stream:m1"}},
		{name: "releaseExecutionWaitSystem", script: releaseExecutionWait},
		{name: "releaseExecutionWaitReleaseOnly", script: releaseExecutionWait},
		{name: "applyRecoveryClaim", script: applyRecoveryClaim, suffixes: recoveryApplySuffixes(
			RecoveryClaim{Current: "m1", Pending: []TurnControl{{MessageID: "m2"}}},
			&TurnControl{Scope: ScopeSystem, MessageID: "m1"},
		)},
	}

	keysToTest := []TurnKey{
		{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()},
		{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()},
		{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()},
	}
	for _, key := range keysToTest {
		wantSlot := uint16(RecoveryBucketFor(key)) * RecoverySlotStride
		wantRecovery, recErr := ts.RecoveryKey(RecoveryBucketFor(key))
		if recErr != nil {
			t.Fatalf("RecoveryKey: %v", recErr)
		}
		for _, tc := range allScripts {
			keys, keyErr := ts.keysFor(key, tc.suffixes)
			if keyErr != nil {
				t.Fatalf("%s keysFor: %v", tc.name, keyErr)
			}
			if len(keys) < 4 {
				t.Fatalf("%s keys len = %d, want >= 4", tc.name, len(keys))
			}
			if keys[3] != wantRecovery {
				t.Fatalf("%s KEYS[4] = %q, want recovery key %q", tc.name, keys[3], wantRecovery)
			}
			for i, k := range keys {
				if slot := redisClusterCRC16Slot(k); slot != wantSlot {
					t.Fatalf("%s KEYS[%d]=%q slot=%d, want %d", tc.name, i+1, k, slot, wantSlot)
				}
			}
			// Must not panic under rueidis ModeCluster InitSlot enforcement.
			reply := tc.script.Exec(ctx, raw, keys, []string{"arg1"})
			if err := reply.Error(); err != nil {
				t.Fatalf("%s Exec on ModeCluster failed: %v", tc.name, err)
			}
		}
	}

	if err := scanBucketDueRecoveryAfter.Exec(ctx, raw, []string{ts.recoveryKey(0)}, []string{"1", "1", "0"}).Error(); err != nil {
		t.Fatalf("single-bucket scan on ModeCluster failed: %v", err)
	}
}

// TestTurnStoreLiveRedisClusterLuaScripts executes real mutating TurnStore Lua scripts
// against a live 3-master Redis 8 Cluster, verifying real state transitions, receipt TTL
// keepalive during recovery backoff, persistent bucket ZSET TTL (-1), and clean prefix teardown.
func TestTurnStoreLiveRedisClusterLuaScripts(t *testing.T) {
	t.Parallel()
	client := redistest.ConnectCluster(t).NewClient(t)
	ts := NewTurnStore(client)
	ctx := t.Context()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := TurnControl{MessageID: "owner-1", ExpectedTurnClock: 0, Payload: `{"text":"hi"}`}
	if wake, admErr := ts.AdmitControl(ctx, key, "", owner); admErr != nil || !wake {
		t.Fatalf("AdmitControl owner = (%t, %v)", wake, admErr)
	}
	lease, ok, err := ts.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Acquire = (%t, %v)", ok, err)
	}
	opening, err := ts.Inspect(ctx, key)
	if err != nil || len(opening.Pending) != 1 || opening.Pending[0].MessageID != owner.MessageID || opening.Version != 1 {
		t.Fatalf("opening control = (%+v, %v)", opening, err)
	}
	acked, err := ts.AckAndInspect(ctx, lease, opening.Pending[0], 4)
	if err != nil || acked.MessageID != owner.MessageID || acked.Scope != ScopeClient || !acked.Running ||
		acked.Version != opening.Version+1 || len(acked.Pending) != 0 {
		t.Fatalf("AckAndInspect: %+v, %v", acked, err)
	}
	if err = ts.Append(ctx, lease, owner.MessageID, `{"request":1,"commit":5}`); err != nil {
		t.Fatalf("Append on live cluster: %v", err)
	}
	tail, tailErr := ts.ReadStreamTail(ctx, key, owner.MessageID)
	if tailErr != nil || !tail.HasFrame || !tail.HasStartCommitIndex || tail.StartCommitIndex != 4 {
		t.Fatalf("ReadStreamTail on live cluster = (%+v, %v), want HasFrame=true StartCommitIndex=4", tail, tailErr)
	}
	snap, err := ts.Inspect(ctx, key)
	if err != nil || snap.MessageID != owner.MessageID || !snap.Running || snap.Version != opening.Version+1 || snap.Scope != ScopeClient {
		t.Fatalf("Inspect after Ack = (%+v, %v)", snap, err)
	}
	if st, vdErr1 := ts.VerifyDispatch(ctx, lease, snap.Version); vdErr1 != nil || st != DispatchReady {
		t.Fatalf("VerifyDispatch ready = (%d, %v)", st, vdErr1)
	}

	// Select resume behind steer without reordering either control.
	steer := TurnControl{MessageID: "s1", ExpectedTurnClock: 1, Payload: `{"text":"steer"}`}
	resume := TurnControl{MessageID: "r1", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
	if _, err = ts.AdmitControl(ctx, key, owner.MessageID, steer); err != nil {
		t.Fatal(err)
	}
	if _, err = ts.AdmitControl(ctx, key, owner.MessageID, resume); err != nil {
		t.Fatal(err)
	}
	snap2, err := ts.Inspect(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if st, vdErr2 := ts.VerifyDispatch(ctx, lease, snap.Version); vdErr2 != nil || st != DispatchControlsChanged {
		t.Fatalf("VerifyDispatch changed = (%d, %v)", st, vdErr2)
	}
	if len(snap2.Pending) != 2 || snap2.Pending[0].MessageID != steer.MessageID || snap2.Pending[1].MessageID != resume.MessageID || snap2.Version != snap.Version+2 {
		t.Fatalf("pending before join = %+v", snap2)
	}
	if err = ts.Join(ctx, lease, snap2.Pending[1]); err != nil {
		t.Fatalf("indexed Join on live cluster: %v", err)
	}
	afterJoin, err := ts.Inspect(ctx, key)
	if err != nil || len(afterJoin.Pending) != 1 || afterJoin.Pending[0].Raw != snap2.Pending[0].Raw || afterJoin.Version != snap2.Version+1 {
		t.Fatalf("post-join order on live cluster = (%+v, %v)", afterJoin, err)
	}
	if err = ts.Consume(ctx, lease, snap2.Pending[0], TurnResult{}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("stale control after Join: %v", err)
	}
	if page, readErr := ts.Read(ctx, key, resume.MessageID, ""); readErr != nil || page.StreamID != owner.MessageID || len(page.Frames) != 1 {
		t.Fatalf("joined stream = (%+v, %v)", page, readErr)
	}

	// Expire lease and shorten customer receipt TTL, then verify ClaimDueRecovery + ApplyRecoveryClaim
	// refresh customer receipt TTL while keeping KEYS[4] recovery ZSET persistent (TTL == -1).
	stateKey, err := ts.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Del().Key(stateKey+":lease").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Expire().Key(stateKey+":receipt:owner-1").Seconds(30).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	recKey, err := ts.RecoveryKey(RecoveryBucketFor(key))
	if err != nil {
		t.Fatal(err)
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Minute)
	if err = raw.Do(ctx, raw.B().Zadd().Key(recKey).ScoreMember().ScoreMember(float64(now.Add(-time.Second).UnixMilli()), member).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	bucket := RecoveryBucketFor(key)
	dueHead, err := ts.ScanBucketDueRecoveryAfter(ctx, bucket, now, nil, 10)
	if err != nil || len(dueHead) != 1 || dueHead[0].Member != member || dueHead[0].Score <= 0 {
		t.Fatalf("ScanBucketDueRecoveryAfter(nil) on live cluster = (%+v, %v)", dueHead, err)
	}
	afterHead := dueHead[0].Cursor()
	dueAfter, err := ts.ScanBucketDueRecoveryAfter(ctx, bucket, now, &afterHead, 10)
	if err != nil || len(dueAfter) != 0 {
		t.Fatalf("ScanBucketDueRecoveryAfter(cursor) on live cluster = (%+v, %v), want empty", dueAfter, err)
	}
	claimRes, err := ts.ClaimDueRecovery(ctx, key, RecoveryClaimOptions{Now: now, ClaimTTL: 10 * time.Second})
	if err != nil || claimRes.Claim == nil {
		t.Fatalf("ClaimDueRecovery on live cluster = (%+v, %v)", claimRes, err)
	}
	if valid, verifyErr := ts.VerifyRecoveryClaim(ctx, *claimRes.Claim); verifyErr != nil || !valid {
		t.Fatalf("VerifyRecoveryClaim on live cluster = (%t, %v)", valid, verifyErr)
	}
	if other, otherErr := ts.ClaimDueRecovery(ctx, key, RecoveryClaimOptions{Now: now}); otherErr != nil || !other.Skipped || other.Claim != nil {
		t.Fatalf("competing claim on live cluster = (%+v, %v)", other, otherErr)
	}
	applyRes, err := ts.ApplyRecoveryClaim(ctx, *claimRes.Claim, RecoveryDecision{
		Action:         RecoveryActionWake,
		EnqueueControl: &TurnControl{Scope: ScopeSystem, MessageID: owner.MessageID, Payload: `{}`},
		Now:            now,
		BaseBackoff:    5 * time.Second,
		MaxBackoff:     30 * time.Second,
	})
	if err != nil || !applyRes.Wake || applyRes.Attempts != 1 {
		t.Fatalf("ApplyRecoveryClaim on live cluster = (%+v, %v)", applyRes, err)
	}
	receiptTTL, err := raw.Do(ctx, raw.B().Ttl().Key(stateKey+":receipt:owner-1").Build()).AsInt64()
	if err != nil || receiptTTL <= 7000 {
		t.Fatalf("customer receipt TTL after ApplyRecoveryClaim = (%d, %v), want refreshed > 7000s", receiptTTL, err)
	}
	recTTL, err := raw.Do(ctx, raw.B().Ttl().Key(recKey).Build()).AsInt64()
	if err != nil || recTTL != -1 {
		t.Fatalf("bucket recovery ZSET TTL on live cluster = (%d, %v), want -1", recTTL, err)
	}

	// Re-acquire and consume the same-ID system control without touching the client.
	lease2, ok, err := ts.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("re-acquire = (%t, %v)", ok, err)
	}
	woken, err := ts.Inspect(ctx, key)
	if err != nil || woken.Version != afterJoin.Version+1 || len(woken.Pending) != 2 || woken.Pending[1].Scope != ScopeSystem || woken.Pending[1].MessageID != owner.MessageID {
		t.Fatalf("system admission = (%+v, %v)", woken, err)
	}
	if err = ts.Consume(ctx, lease2, woken.Pending[1], TurnResult{}); err != nil {
		t.Fatalf("consume system entry: %v", err)
	}
	if more, err := ts.Finish(ctx, lease2, owner, TurnResult{Clock: 1}); err != nil || !more {
		t.Fatalf("Finish with pending controls = (%t, %v), want (true, nil)", more, err)
	}
	if valid, verifyErr := ts.VerifyRecoveryClaim(ctx, *claimRes.Claim); verifyErr != nil || valid {
		t.Fatalf("stale claim on live cluster = (%t, %v)", valid, verifyErr)
	}
}

func queuedClusterCompact(ctx context.Context, t *testing.T, ts *TurnStore) (TurnLease, TurnControl, TurnControl) {
	t.Helper()
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := TurnControl{MessageID: "owner", Payload: `{"text":"question"}`}
	if _, err := ts.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := ts.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire: %t, %v", acquired, err)
	}
	view, err := ts.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("opening: %+v, %v", view, err)
	}
	if _, err = ts.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
		t.Fatal(err)
	}
	compact := TurnControl{MessageID: "summary", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"compact","resume":true}}`}
	if _, err = ts.AdmitControl(ctx, key, owner.MessageID, compact); err != nil {
		t.Fatal(err)
	}
	view, err = ts.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != compact.MessageID || view.Pending[0].Raw == "" {
		t.Fatalf("queued compact: %+v, %v", view, err)
	}
	return lease, owner, view.Pending[0]
}

func TestCompactCancelBindingOnRedisCluster(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.ConnectCluster(t).NewClient(t)
	ts := NewTurnStore(client)
	const commandID = "control:summary"
	for _, tc := range []struct {
		name     string
		consumed bool
		want     string
	}{
		{name: "RelinquishPending", want: commandID},
		{name: "RelinquishConsumed", consumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease, owner, compact := queuedClusterCompact(ctx, t, ts)
			command := CancelCommand{CommandID: commandID, Raw: compact.Raw}
			if tc.consumed {
				if err := ts.Consume(ctx, lease, compact, TurnResult{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := ts.Cancel(ctx, lease.TurnKey, owner.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
				t.Fatal(err)
			}
			if tc.consumed {
				view, err := ts.SealForClose(ctx, lease, command, true)
				if err != nil || view.Cancel == nil || view.Cancel.CommandID != "" {
					t.Fatalf("consumed command bound at seal: %+v, %v", view.Cancel, err)
				}
			}
			if wake, err := ts.Relinquish(ctx, lease, true, command); err != nil || !wake {
				t.Fatalf("release: wake=%t, %v", wake, err)
			}
			view, err := ts.Inspect(ctx, lease.TurnKey)
			if err != nil || view.Running || view.Cancel == nil || view.Cancel.CommandID != tc.want {
				t.Fatalf("handoff binding: %+v, %v, want %q", view.Cancel, err, tc.want)
			}
		})
	}
	lease, owner, compact := queuedClusterCompact(ctx, t, ts)
	key := lease.TurnKey
	command := CancelCommand{CommandID: commandID, Raw: compact.Raw}
	view, err := ts.SealForClose(ctx, lease, command, true)
	if err != nil || view.Cancel != nil {
		t.Fatalf("handoff without a stop: %+v, %v", view, err)
	}
	if err = ts.Cancel(ctx, key, owner.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	stale := lease
	stale.Token = "stale"
	if _, err = ts.SealForClose(ctx, stale, command, false); !errors.Is(err, ErrTurnLeaseLost) {
		t.Fatalf("stale lease bound a command: %v", err)
	}
	if wake, releaseErr := ts.Relinquish(ctx, stale, false, command); releaseErr != nil || wake {
		t.Fatalf("stale relinquish: wake=%t, %v", wake, releaseErr)
	}
	// The same message ID and payload do not identify a different delivery.
	otherRaw, _ := compact.envelope(strconv.FormatInt(compact.ExpectedTurnClock, 10))
	view, err = ts.SealForClose(ctx, lease, CancelCommand{CommandID: commandID, Raw: otherRaw}, false)
	if err != nil || view.Cancel == nil || view.Cancel.CommandID != "" || !view.Running {
		t.Fatalf("different delivery bound: %+v, %v", view, err)
	}
	for _, id := range []string{commandID, "control:other"} {
		view, err = ts.SealForClose(ctx, lease, CancelCommand{CommandID: id, Raw: compact.Raw}, false)
		if err != nil || view.Cancel == nil || view.Cancel.CommandID != commandID || view.Cancel.TargetMessageID != owner.MessageID {
			t.Fatalf("stop binding: %+v, %v", view.Cancel, err)
		}
	}
	if _, err = ts.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	claim, err := ts.ClaimDueRecovery(ctx, key, RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil || claim.Claim.Cancel == nil || claim.Claim.Cancel.CommandID != commandID || claim.Claim.Cancel.StopID != view.Cancel.StopID {
		t.Fatalf("claim lost the stop binding: %+v, %v", claim.Claim, err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := ts.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(state).FieldValue().FieldValue("cancel_command", "control:drift").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	applied, err := ts.ApplyRecoveryClaim(ctx, *claim.Claim, RecoveryDecision{Action: RecoveryActionWake})
	if err != nil || !applied.Stale || applied.Wake {
		t.Fatalf("stale command binding applied: %+v, %v", applied, err)
	}
	lease, acquired, err := ts.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("reacquire: %t, %v", acquired, err)
	}
	if more, finishErr := ts.Finish(ctx, lease, owner, TurnResult{Clock: 1}); finishErr != nil || !more {
		t.Fatalf("finish: %t, %v", more, finishErr)
	}
	if exists, err := raw.Do(ctx, raw.B().Hexists().Key(state).Field("cancel_command").Build()).AsInt64(); err != nil || exists != 0 {
		t.Fatalf("stale binding after finish: %d, %v", exists, err)
	}
}

func startFakeClusterRESPServer(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake cluster RESP server: %v", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split fake cluster addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse fake cluster port: %v", err)
	}

	clusterSlotsReply := fmt.Sprintf(
		"*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n$%d\r\n%s\r\n:%d\r\n$4\r\nnode\r\n",
		len(host), host, port,
	)
	clusterShardsReply := fmt.Sprintf(
		"*1\r\n%%2\r\n$5\r\nslots\r\n*2\r\n:0\r\n:16383\r\n$5\r\nnodes\r\n*1\r\n%%4\r\n$8\r\nendpoint\r\n$%d\r\n%s\r\n$4\r\nport\r\n:%d\r\n$4\r\nrole\r\n$6\r\nmaster\r\n$6\r\nhealth\r\n$6\r\nonline\r\n",
		len(host), host, port,
	)

	var (
		mu     sync.Mutex
		closed bool
		conns  = make(map[net.Conn]struct{})
		wg     sync.WaitGroup
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		closed = true
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
		wg.Wait()
	})

	wg.Go(func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			mu.Unlock()
			wg.Go(func() {
				defer func() {
					mu.Lock()
					delete(conns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()
				serveFakeClusterConn(conn, clusterSlotsReply, clusterShardsReply)
			})
		}
	})
	return ln.Addr().String()
}

func serveFakeClusterConn(c net.Conn, clusterSlotsReply, clusterShardsReply string) {
	r := bufio.NewReader(c)
	for {
		args, err := readClusterRESPCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		var reply string
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			reply = "%2\r\n$5\r\nproto\r\n:3\r\n$7\r\nversion\r\n$5\r\n8.0.0\r\n"
		case "PING":
			reply = "+PONG\r\n"
		case "CLUSTER":
			sub := ""
			if len(args) > 1 {
				sub = strings.ToUpper(args[1])
			}
			switch sub {
			case "SHARDS":
				reply = clusterShardsReply
			case "SLOTS":
				reply = clusterSlotsReply
			default:
				reply = "+OK\r\n"
			}
		case "SCRIPT":
			reply = "$40\r\n0123456789abcdef0123456789abcdef01234567\r\n"
		case "EVAL", "EVALSHA":
			reply = ":1\r\n"
		default:
			reply = "+OK\r\n"
		}
		if _, wErr := c.Write([]byte(reply)); wErr != nil {
			return
		}
	}
}

func readClusterRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil || count < 0 {
		return nil, io.EOF
	}
	args := make([]string, count)
	for i := range count {
		hdr, hErr := r.ReadString('\n')
		if hErr != nil || !strings.HasPrefix(hdr, "$") {
			return nil, io.EOF
		}
		n, convErr := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if convErr != nil || n < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, n+2)
		if _, fErr := io.ReadFull(r, buf); fErr != nil {
			return nil, fErr
		}
		args[i] = string(buf[:n])
	}
	return args, nil
}
