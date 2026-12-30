package store

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	wakeupNudgeListSuffix   = "wakeup:nudge"
	wakeupNudgeSignalSuffix = "wakeup:nudge:sig"
	wakeupNudgeMaxLen       = "4095"
	wakeupNudgeTTLSeconds   = "30"
)

var pushWakeupNudge = rueidis.NewLuaScript(`
redis.call("LPUSH", KEYS[1], ARGV[1])
redis.call("LTRIM", KEYS[1], 0, ` + wakeupNudgeMaxLen + `)
redis.call("EXPIRE", KEYS[1], ` + wakeupNudgeTTLSeconds + `)
redis.call("PUBLISH", ARGV[2], "")
return 1
`)

// PushWakeupNudge records a best-effort wakeup hint in a bounded short-TTL Redis list
// and signals idle workers via a single static Pub/Sub channel so workers can wake
// immediately without waiting for the durable River poll interval.
func (s *TurnStore) PushWakeupNudge(ctx context.Context, key TurnKey) error {
	if s == nil || s.client == nil {
		return nil
	}
	if key.TenantID == uuid.Nil() || key.SessionID.IsZero() {
		return nil
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return err
	}
	listKey := s.prefix + wakeupNudgeListSuffix
	sigCh := s.prefix + wakeupNudgeSignalSuffix
	val := key.TenantID.String() + ":" + key.SessionID.String()
	return pushWakeupNudge.Exec(ctx, rc, []string{listKey}, []string{val, sigCh}).Error()
}

// PopWakeupNudges pops up to count pending wakeup hints from the bounded nudge list, oldest first,
// so sessions that waited for a free slot are not overtaken by newer ones.
// Each popped item is delivered to at most one worker replica, avoiding thundering herds.
func (s *TurnStore) PopWakeupNudges(ctx context.Context, count int) ([]TurnKey, error) {
	if s == nil || s.client == nil || count <= 0 {
		return nil, nil
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	listKey := s.prefix + wakeupNudgeListSuffix
	raw, err := rc.Do(ctx, rc.B().Rpop().Key(listKey).Count(int64(count)).Build()).AsStrSlice()
	if err != nil {
		if errors.Is(err, rueidis.Nil) {
			return nil, nil
		}
		return nil, mapTurnErr(err)
	}
	keys := make([]TurnKey, 0, len(raw))
	for _, entry := range raw {
		tStr, sStr, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		tenantID, tErr := uuid.Parse(tStr)
		if tErr != nil || tenantID == uuid.Nil() {
			continue
		}
		sessionID, sErr := public.ParseSessionID(sStr)
		if sErr != nil || sessionID.IsZero() {
			continue
		}
		keys = append(keys, TurnKey{TenantID: tenantID, SessionID: sessionID})
	}
	return keys, nil
}

// WatchWakeupNudge subscribes to the static wakeup nudge signal channel and invokes onSignal
// whenever new hints are pushed or after a Pub/Sub reconnect.
func (s *TurnStore) WatchWakeupNudge(ctx context.Context, onSignal func(context.Context, redis.Signal)) error {
	if s == nil || s.client == nil {
		return nil
	}
	bus := s.client.PubSub()
	if bus == nil {
		return nil
	}
	return bus.WatchSignal(ctx, s.prefix+wakeupNudgeSignalSuffix, onSignal, nil)
}
