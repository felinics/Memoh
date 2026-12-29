package store

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestExecutionWaitFitsTurnRetention(t *testing.T) {
	t.Parallel()
	safety, err := strconv.ParseInt(safetyTTLSeconds, 10, 64)
	if err != nil || domain.MaxExecutionWaitMS != min(safety, 24*60*60)*1000 {
		t.Fatalf("wait limit %d ms does not match turn safety TTL %s s: %v", domain.MaxExecutionWaitMS, safetyTTLSeconds, err)
	}
	now := time.Now().UTC()
	limit := now.Add(domain.MaxExecutionWait)
	call := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitExecution, InstanceID: domain.NewToolInstanceID(),
		WorkspaceID: "workspace", ExecutionID: "execution", DispatchID: "dispatch", TimeoutAt: &limit,
	}
	if last, err := lastWaitDeadline([]domain.PendingToolCall{call}, now); err != nil || !last.Equal(limit) {
		t.Fatalf("maximum wait: %v, %v", last, err)
	}
	if !CanParkExecutionWaits([]domain.PendingToolCall{call}, now) {
		t.Fatal("expected valid future execution wait to be parkable")
	}
	elapsed := call
	elapsed.InstanceID, elapsed.TimeoutAt = domain.NewToolInstanceID(), &now
	calls := []domain.PendingToolCall{elapsed, call}
	if last, err := lastWaitDeadline(calls, now); err != nil || !last.IsZero() {
		t.Fatalf("elapsed wait must keep the turn runnable: %v, %v", last, err)
	}
	if CanParkExecutionWaits(calls, now) {
		t.Fatal("elapsed wait must not be parkable")
	}
	calls[1].TimeoutAt = new(limit.Add(time.Nanosecond))
	if last, err := lastWaitDeadline(calls, now); !errors.Is(err, domain.ErrExecutionWaitTooLong) || !last.IsZero() {
		t.Fatalf("elapsed wait masked an excessive deadline: %v, %v", last, err)
	}
	if _, err := lastWaitDeadline(nil, now); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("empty wait batch: %v", err)
	}
	eventTooLate := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitEvent, InstanceID: domain.NewToolInstanceID(),
		Arguments: []byte(`{"events":["terminal:job:exited"],"message":"waiting","timeout":60}`),
		TimeoutAt: new(limit.Add(time.Hour)),
	}
	eventElapsed := eventTooLate
	eventElapsed.InstanceID, eventElapsed.TimeoutAt = domain.NewToolInstanceID(), new(now.Add(-time.Minute))
	if _, err := lastWaitDeadline([]domain.PendingToolCall{eventTooLate, eventElapsed}, now); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("event-only batch: %v", err)
	}
	if last, err := lastWaitDeadline([]domain.PendingToolCall{eventTooLate, eventElapsed, call}, now); err != nil || !last.Equal(limit) {
		t.Fatalf("mixed batch used event deadline: %v, %v", last, err)
	}
	if !CanParkExecutionWaits([]domain.PendingToolCall{eventElapsed, call}, now) {
		t.Fatal("mixed batch with valid future execution wait must be parkable")
	}
	if last, err := lastWaitDeadline([]domain.PendingToolCall{eventElapsed, elapsed}, now); err != nil || !last.IsZero() {
		t.Fatalf("mixed batch with elapsed execution wait: %v, %v", last, err)
	}
	zero := time.Time{}
	for name, bad := range map[string]domain.PendingToolCall{
		"nil deadline":  {Kind: call.Kind, InstanceID: call.InstanceID, WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, DispatchID: call.DispatchID},
		"zero deadline": {Kind: call.Kind, InstanceID: call.InstanceID, WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, DispatchID: call.DispatchID, TimeoutAt: &zero},
		"no instance":   {Kind: call.Kind, WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, DispatchID: call.DispatchID, TimeoutAt: &limit},
	} {
		if _, err := lastWaitDeadline([]domain.PendingToolCall{eventElapsed, bad}, now); !errors.Is(err, ErrTurnConflict) {
			t.Fatalf("%s: got %v, want ErrTurnConflict", name, err)
		}
		if CanParkExecutionWaits([]domain.PendingToolCall{eventElapsed, bad}, now) {
			t.Fatalf("%s must not be parkable", name)
		}
	}
}

func TestExecutionWaitOwnerProof(t *testing.T) {
	t.Parallel()
	clientID := uuid.NewV7().String()
	zero := ExecutionWaitOwner{}
	if !zero.IsZero() || zero.validate() != nil {
		t.Fatalf("zero owner must be valid: %+v", zero)
	}
	validClient := ExecutionWaitOwner{ClientMessageID: clientID}
	if validClient.IsZero() || validClient.validate() != nil {
		t.Fatalf("valid client owner rejected: %v", validClient.validate())
	}
	for name, id := range map[string]string{
		"uppercase": strings.ToUpper(clientID),
		"zero uuid": uuid.Nil().String(),
		"system id": NewInternalOwnerID(),
		"arbitrary": "not-a-uuid",
	} {
		if err := (ExecutionWaitOwner{ClientMessageID: id}).validate(); err == nil {
			t.Fatalf("invalid client id %s (%q) accepted", name, id)
		}
	}
	for name, target := range map[string]*InternalTurnTarget{
		"minimum":  {RevertClock: 0, OriginTurnClock: 1, TurnClock: 1},
		"takeover": {RevertClock: 2, OriginTurnClock: 4, TurnClock: 6},
	} {
		owner := ExecutionWaitOwner{SystemTarget: target}
		if owner.IsZero() || owner.validate() != nil {
			t.Fatalf("valid system target %s rejected: %v", name, owner.validate())
		}
	}
	for name, target := range map[string]*InternalTurnTarget{
		"negative revert":  {RevertClock: -1, OriginTurnClock: 1, TurnClock: 1},
		"zero origin":      {RevertClock: 0, OriginTurnClock: 0, TurnClock: 1},
		"negative origin":  {RevertClock: 0, OriginTurnClock: -1, TurnClock: 1},
		"turn before orig": {RevertClock: 0, OriginTurnClock: 4, TurnClock: 3},
	} {
		if err := (ExecutionWaitOwner{SystemTarget: target}).validate(); err == nil {
			t.Fatalf("invalid system target %s accepted", name)
		}
	}
	both := ExecutionWaitOwner{ClientMessageID: clientID, SystemTarget: &InternalTurnTarget{RevertClock: 0, OriginTurnClock: 1, TurnClock: 1}}
	if err := both.validate(); err == nil {
		t.Fatal("owner setting both client and system identities accepted")
	}
	var nilStore *TurnStore
	key := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if restored, err := nilStore.ReleaseExecutionWait(t.Context(), TurnLease{TurnKey: key, Token: "tok"}, ExecutionWaitRecovery{Owner: validClient, KeepRecovery: true}); err == nil || restored {
		t.Fatalf("KeepRecovery with non-zero owner accepted: restored=%t err=%v", restored, err)
	}
	if restored, err := nilStore.ReleaseExecutionWait(t.Context(), TurnLease{TurnKey: key, Token: "tok"}, ExecutionWaitRecovery{Owner: both}); err == nil || restored {
		t.Fatalf("invalid owner bypassed validation: restored=%t err=%v", restored, err)
	}
	if got := (TurnControl{MessageID: "sys:owner", Scope: ScopeSystem}).suffixes(); !slices.Equal(got, []string{":system-receipt:sys:owner"}) {
		t.Fatalf("system suffixes = %v", got)
	}
	if got := (TurnControl{MessageID: clientID, Scope: ScopeClient}).suffixes(); !slices.Equal(got, []string{":receipt:" + clientID, ":stream:" + clientID}) {
		t.Fatalf("client suffixes = %v", got)
	}
	if parked, err := nilStore.Park(t.Context(), TurnLease{TurnKey: key, Token: "tok"}, TurnControl{MessageID: "owner"}, nil); !errors.Is(err, ErrTurnConflict) || parked {
		t.Fatalf("empty scope Park = (%t, %v), want ErrTurnConflict", parked, err)
	}
}

func TestExecutionWaitReleaseSystemOwner(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inRecovery := func(key TurnKey) bool {
		t.Helper()
		recKey, recErr := turns.RecoveryKey(RecoveryBucketFor(key))
		if recErr != nil {
			t.Fatal(recErr)
		}
		member, memErr := EncodeRecoveryMember(key)
		if memErr != nil {
			t.Fatal(memErr)
		}
		_, zErr := raw.Do(ctx, raw.B().Zscore().Key(recKey).Member(member).Build()).AsFloat64()
		if rueidis.IsRedisNil(zErr) {
			return false
		}
		if zErr != nil {
			t.Fatal(zErr)
		}
		return true
	}

	// 1. System owner publication writes full clocks and clears stream markers without creating customer keys.
	sysKey := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	sysState, err := turns.StateKey(sysKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(sysState).FieldValue().
		FieldValue("stream_start_commit_index", "7").
		FieldValue("current_stream_mismatched", "1").
		FieldValue("wd_attempts", "3").
		Build()).Error(); err != nil {
		t.Fatal(err)
	}
	sysLease, ok, err := turns.ReserveExecutionWait(ctx, sysKey)
	if err != nil || !ok {
		t.Fatalf("reserve system slot: %t, %v", ok, err)
	}
	target := &InternalTurnTarget{RevertClock: 2, OriginTurnClock: 4, TurnClock: 6}
	restored, err := turns.ReleaseExecutionWait(ctx, sysLease, ExecutionWaitRecovery{
		Owner: ExecutionWaitOwner{SystemTarget: target},
	})
	if err != nil || !restored {
		t.Fatalf("release system owner: restored=%t err=%v", restored, err)
	}
	fields, err := raw.Do(ctx, raw.B().Hgetall().Key(sysState).Build()).AsStrMap()
	if err != nil {
		t.Fatal(err)
	}
	if !IsInternalID(fields["current"]) || fields["current_scope"] != string(ScopeSystem) || fields["current_delivery"] == "" ||
		fields["active_revert_clock"] != "2" || fields["origin_turn_clock"] != "4" || fields["turn_clock"] != "6" ||
		fields["version"] != "1" {
		t.Fatalf("unexpected system owner state: %+v", fields)
	}
	for _, cleared := range []string{"stream_start_commit_index", "current_stream_mismatched", "wd_attempts", "wd_claim", "closing", "phase"} {
		if _, exists := fields[cleared]; exists {
			t.Fatalf("system publish left stale field %q: %+v", cleared, fields)
		}
	}
	if ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(sysState).Build()).AsInt64(); ttlErr != nil || ttl <= 0 {
		t.Fatalf("system state TTL = (%d, %v)", ttl, ttlErr)
	}
	if exists, exErr := raw.Do(ctx, raw.B().Exists().Key(sysState+":lease").Build()).AsInt64(); exErr != nil || exists != 0 {
		t.Fatalf("lease survived system release: %d, %v", exists, exErr)
	}
	if !inRecovery(sysKey) {
		t.Fatal("system owner release did not index session for recovery")
	}
	for _, pattern := range []string{sysState + ":receipt:*", sysState + ":stream:*", sysState + ":system-receipt:*"} {
		keys, scanErr := raw.Do(ctx, raw.B().Keys().Pattern(pattern).Build()).AsStrSlice()
		if scanErr != nil || len(keys) != 0 {
			t.Fatalf("unexpected keys for %q: %v, %v", pattern, keys, scanErr)
		}
	}
	nextLease, acquired, err := turns.Acquire(ctx, sysKey)
	if err != nil || !acquired {
		t.Fatalf("successor acquire after system publish: %t, %v", acquired, err)
	}
	snap, err := turns.Inspect(ctx, sysKey)
	if err != nil || !snap.Running || snap.Scope != ScopeSystem || snap.MessageID != fields["current"] ||
		snap.ActiveTarget == nil || *snap.ActiveTarget != *target {
		t.Fatalf("inspect after system publish: %+v, %v", snap, err)
	}
	if err = turns.VerifyRunning(ctx, nextLease); err != nil {
		t.Fatalf("VerifyRunning after system acquire: %v", err)
	}

	// 2. Client publication deletes residual system clock fields.
	clientKey := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	clientID := uuid.NewV7().String()
	clientState, err := turns.StateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(clientState).FieldValue().
		FieldValue("active_revert_clock", "2").
		FieldValue("origin_turn_clock", "4").
		FieldValue("turn_clock", "6").
		FieldValue("current_stream_mismatched", "1").
		FieldValue("wd_attempts", "2").
		Build()).Error(); err != nil {
		t.Fatal(err)
	}
	clientLease, ok, err := turns.ReserveExecutionWait(ctx, clientKey)
	if err != nil || !ok {
		t.Fatalf("reserve client slot: %t, %v", ok, err)
	}
	restored, err = turns.ReleaseExecutionWait(ctx, clientLease, ExecutionWaitRecovery{
		Owner: ExecutionWaitOwner{ClientMessageID: clientID},
	})
	if err != nil || !restored {
		t.Fatalf("release client owner: restored=%t err=%v", restored, err)
	}
	cFields, err := raw.Do(ctx, raw.B().Hgetall().Key(clientState).Build()).AsStrMap()
	if err != nil {
		t.Fatal(err)
	}
	if cFields["current"] != clientID || cFields["current_scope"] != string(ScopeClient) || cFields["current_delivery"] == "" || cFields["version"] != "1" {
		t.Fatalf("unexpected client owner state: %+v", cFields)
	}
	for _, cleared := range []string{"active_revert_clock", "origin_turn_clock", "turn_clock", "current_stream_mismatched", "wd_attempts", "wd_claim", "closing", "phase"} {
		if _, exists := cFields[cleared]; exists {
			t.Fatalf("client publish left stale field %q: %+v", cleared, cFields)
		}
	}
	if delivery, dErr := raw.Do(ctx, raw.B().Hget().Key(clientState+":receipt:"+clientID).Field("delivery").Build()).ToString(); dErr != nil || delivery != cFields["current_delivery"] {
		t.Fatalf("client receipt delivery = (%q, %v), want %q", delivery, dErr, cFields["current_delivery"])
	}
	if !inRecovery(clientKey) {
		t.Fatal("client owner release did not index session for recovery")
	}

	// 3. Existing client receipt alias or clock returns ErrTurnDeliveryMismatch (-5), not ErrTurnConflict (-1).
	for _, conflictField := range []string{"alias", "clock"} {
		t.Run("client_receipt_"+conflictField, func(t *testing.T) {
			k := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
			msgID := uuid.NewV7().String()
			sk, skErr := turns.StateKey(k)
			if skErr != nil {
				t.Fatal(skErr)
			}
			val := "3"
			if conflictField == "alias" {
				val = uuid.NewV7().String()
			}
			if hErr := raw.Do(ctx, raw.B().Hset().Key(sk+":receipt:"+msgID).FieldValue().FieldValue(conflictField, val).Build()).Error(); hErr != nil {
				t.Fatal(hErr)
			}
			l, got, resErr := turns.ReserveExecutionWait(ctx, k)
			if resErr != nil || !got {
				t.Fatalf("reserve: %t, %v", got, resErr)
			}
			pub, relErr := turns.ReleaseExecutionWait(ctx, l, ExecutionWaitRecovery{
				Owner: ExecutionWaitOwner{ClientMessageID: msgID},
			})
			if pub || !errors.Is(relErr, ErrTurnDeliveryMismatch) || errors.Is(relErr, ErrTurnConflict) {
				t.Fatalf("release with receipt %s = (%t, %v), want ErrTurnDeliveryMismatch", conflictField, pub, relErr)
			}
			if exists, exErr := raw.Do(ctx, raw.B().Exists().Key(sk+":lease").Build()).AsInt64(); exErr != nil || exists != 0 {
				t.Fatalf("lease survived mismatch release: %d, %v", exists, exErr)
			}
			if cur, _ := raw.Do(ctx, raw.B().Hget().Key(sk).Field("current").Build()).ToString(); cur != "" {
				t.Fatalf("mismatch release published owner %q", cur)
			}
		})
	}

	// 4. KeepRecovery retains the recovery index when releasing an empty slot without publishing an owner.
	keepKey := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	keepState, err := turns.StateKey(keepKey)
	if err != nil {
		t.Fatal(err)
	}
	keepLease, ok, err := turns.ReserveExecutionWait(ctx, keepKey)
	if err != nil || !ok {
		t.Fatalf("reserve keep slot: %t, %v", ok, err)
	}
	recKey, err := turns.RecoveryKey(RecoveryBucketFor(keepKey))
	if err != nil {
		t.Fatal(err)
	}
	member, err := EncodeRecoveryMember(keepKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Zrem().Key(recKey).Member(member).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	restored, err = turns.ReleaseExecutionWait(ctx, keepLease, ExecutionWaitRecovery{KeepRecovery: true})
	if err != nil || restored {
		t.Fatalf("keep release = (%t, %v), want (false, nil)", restored, err)
	}
	if !inRecovery(keepKey) {
		t.Fatal("KeepRecovery did not index empty slot")
	}
	kFields, err := raw.Do(ctx, raw.B().Hgetall().Key(keepState).Build()).AsStrMap()
	if err != nil {
		t.Fatal(err)
	}
	if kFields["current"] != "" || kFields["version"] != "" || kFields["phase"] != "" || kFields["wd_claim"] != "" {
		t.Fatalf("KeepRecovery modified owner or kept reservation fields: %+v", kFields)
	}
	if exists, exErr := raw.Do(ctx, raw.B().Exists().Key(keepState+":lease").Build()).AsInt64(); exErr != nil || exists != 0 {
		t.Fatalf("lease survived KeepRecovery release: %d, %v", exists, exErr)
	}

	// 5. Non-vacant slot at release returns ErrTurnConflict (-1) and preserves queued work.
	busyKey := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	busyLease, ok, err := turns.ReserveExecutionWait(ctx, busyKey)
	if err != nil || !ok {
		t.Fatalf("reserve busy slot: %t, %v", ok, err)
	}
	if _, err = turns.AdmitControl(ctx, busyKey, "", TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"race"}`}); err != nil {
		t.Fatal(err)
	}
	restored, err = turns.ReleaseExecutionWait(ctx, busyLease, ExecutionWaitRecovery{
		Owner: ExecutionWaitOwner{SystemTarget: target},
	})
	if restored || !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("non-vacant release = (%t, %v), want ErrTurnConflict", restored, err)
	}
	after, err := turns.Inspect(ctx, busyKey)
	if err != nil || after.Running || after.MessageID != "" || len(after.Pending) != 1 || !inRecovery(busyKey) {
		t.Fatalf("non-vacant release altered state: %+v, %v", after, err)
	}

	// Closing flag set after reservation also rejects publication with ErrTurnConflict (-1).
	closingKey := TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	closingState, err := turns.StateKey(closingKey)
	if err != nil {
		t.Fatal(err)
	}
	closingLease, ok, err := turns.ReserveExecutionWait(ctx, closingKey)
	if err != nil || !ok {
		t.Fatalf("reserve closing slot: %t, %v", ok, err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(closingState).FieldValue().FieldValue("closing", "1").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	restored, err = turns.ReleaseExecutionWait(ctx, closingLease, ExecutionWaitRecovery{
		Owner: ExecutionWaitOwner{SystemTarget: target},
	})
	if restored || !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("closing release = (%t, %v), want ErrTurnConflict", restored, err)
	}
	if closingVal, _ := raw.Do(ctx, raw.B().Hget().Key(closingState).Field("closing").Build()).ToString(); closingVal != "1" {
		t.Fatalf("closing release cleared closing flag: %q", closingVal)
	}
}
