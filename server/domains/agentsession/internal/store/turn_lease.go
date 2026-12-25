package store

import (
	"context"
	"strconv"
	"uuid"

	"github.com/redis/rueidis"
)

const requireLease = sessionKeys + `
if redis.call("GET", lease) ~= ARGV[1] or redis.call("PTTL", lease) <= 0 then
  return -2
end
`

const requireRunning = requireLease + `
if redis.call("HEXISTS", state, "cancel") == 1 then return -3 end
`

const grant = `
redis.call("SET", lease, ARGV[1], "PX", 20000)
`

var acquire = rueidis.NewLuaScript(sessionKeys + `
if redis.call("PTTL", lease) > 0 then return 0 end
if redis.call("LLEN", controls) == 0 and redis.call("HEXISTS", state, "current") == 0 then return 0 end
` + grant + `
redis.call("HSET", state, "phase", "running")
refreshTTL(state)
refreshTTL(controls)
notify(state)
return 1
`)

var (
	renew = rueidis.NewLuaScript(requireLease + grant + `
refreshTTL(state)
refreshTTL(controls)
for i = 4, #KEYS do
  refreshTTL(KEYS[i])
end
return 1
`)
	verify        = rueidis.NewLuaScript(requireLease + `return 1`)
	verifyRunning = rueidis.NewLuaScript(requireRunning + `return 1`)
	notify        = rueidis.NewLuaScript(requireLease + `notify(state) return 1`)
	sealForClose  = rueidis.NewLuaScript(requireLease + `
if redis.call("HEXISTS", state, "cancel") == 0 then
  redis.call("HSET", state, "closing", "1")
  refreshTTL(state)
end
return 1
`)
	unsealClose = rueidis.NewLuaScript(requireLease + `
redis.call("HDEL", state, "closing")
refreshTTL(state)
return 1
`)
)

var setPhase = rueidis.NewLuaScript(requireLease + `
if redis.call("HGET", state, "phase") ~= ARGV[2] then
  redis.call("HSET", state, "phase", ARGV[2])
  refreshTTL(state)
  notify(state)
end
return 1
`)

// A failed turn must not create fresh River jobs forever for the same input.
// Admission and consumption advance version; a stop changes only cancel.
var relinquish = rueidis.NewLuaScript(sessionKeys + `
if redis.call("GET", lease) ~= ARGV[1] or redis.call("PTTL", lease) <= 0 then return 0 end
redis.call("DEL", lease)
redis.call("HDEL", state, "phase")
refreshTTL(state)
refreshTTL(controls)
notify(state)
if ARGV[2] == "true" then return 1 end
local version, retried = unpack(redis.call("HMGET", state, "version", "retried"))
local target = (version or "") .. ":" .. redis.call("HEXISTS", state, "cancel")
if retried == target then return 0 end
redis.call("HSET", state, "retried", target)
refreshTTL(state)
return 1
`)

func (s *TurnStore) Acquire(ctx context.Context, key TurnKey) (TurnLease, bool, error) {
	l := TurnLease{TurnKey: key, Token: uuid.NewV4().String()}
	ok, err := status(s.run(ctx, key, acquire, "", l.Token))
	if !ok {
		return TurnLease{}, false, err
	}
	return l, true, nil
}

// Renew extends the lease and backstop TTLs for state, controls, and any active
// or queued message receipts (and the active turn stream when provided).
func (s *TurnStore) Renew(ctx context.Context, l TurnLease, activeIDs ...string) error {
	var suffixes []string
	if len(activeIDs) > 0 {
		seen := make(map[string]struct{}, len(activeIDs))
		suffixes = make([]string, 0, len(activeIDs)+1)
		for i, id := range activeIDs {
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			suffixes = append(suffixes, ":receipt:"+id)
			if i == 0 {
				suffixes = append(suffixes, ":stream:"+id)
			}
		}
	}
	_, err := status(s.runSuffixes(ctx, l.TurnKey, renew, suffixes, l.Token))
	return err
}

// Relinquish releases only a live grant and reports whether to wake a successor.
// Shutdown transfers work without consuming its one recovery handoff.
func (s *TurnStore) Relinquish(ctx context.Context, l TurnLease, shutdown bool) (bool, error) {
	return status(s.run(ctx, l.TurnKey, relinquish, "", l.Token, strconv.FormatBool(shutdown)))
}

// Verify also permits the current owner to settle a cancelled turn.
func (s *TurnStore) Verify(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, verify, "", l.Token))
	return err
}

// VerifyRunning additionally rejects normal execution after a stop request.
func (s *TurnStore) VerifyRunning(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, verifyRunning, "", l.Token))
	return err
}

// SealForClose prevents late stop requests or follow-ups from racing with PG turn closure
// unless a stop intent was already recorded before sealing.
func (s *TurnStore) SealForClose(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, sealForClose, "", l.Token))
	return err
}

// UnsealClose reopens stop and follow-up admission only after a successor has
// claimed PostgreSQL ownership on an open turn, fencing any previous owner.
func (s *TurnStore) UnsealClose(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, unsealClose, "", l.Token))
	return err
}

func (s *TurnStore) SetPhase(ctx context.Context, l TurnLease, phase string) error {
	_, err := status(s.run(ctx, l.TurnKey, setPhase, "", l.Token, phase))
	return err
}

// Notify invalidates a committed history head without changing the queue version.
func (s *TurnStore) Notify(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, notify, "", l.Token))
	return err
}
