package link

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// Compare fixed-width decimal positions as strings. Lua numbers cannot
// distinguish consecutive epochs above 2^53. A close fences delayed refreshes
// of the exact assignment even when the route itself has already expired.
var changeRoute = rueidis.NewLuaScript(`
local route, history = KEYS[1], KEYS[2]
local op, cred, pos, holder = ARGV[1], ARGV[2], ARGV[3], ARGV[4]
if op == 'revoke' then
  redis.call('HSET', history, 'revoked:' .. cred, '1')
  if redis.call('HGET', route, 'credential') == cred then redis.call('DEL', route) end
  return 1
end
local previous = redis.call('HGET', history, 'position')
local owner = cred .. '/' .. holder
if previous and (pos < previous or (pos == previous and redis.call('HGET', history, 'owner') ~= owner)) then
  return 0
end
if redis.call('HEXISTS', history, 'revoked:' .. cred) == 1 then return 0 end
if op == 'close' then
  if previous ~= pos then return 0 end
  redis.call('HSET', history, 'position', pos, 'owner', '')
  redis.call('DEL', route)
  return 1
end
if not previous or pos > previous then
  redis.call('HSET', history, 'position', pos, 'owner', owner)
end
local changed = redis.call('HGET', route, 'position') ~= pos
if changed then redis.call('HSET', route, 'position', pos, 'credential', cred, 'holder', holder) end
redis.call('EXPIRE', route, 60)
if changed then return 2 end
return 1
`)

var errInvalidRoute = errors.New("workspace link: invalid route")

// Route identifies the connector and the exact connection it holds. The
// holder is an instance ID, never an address supplied by a daemon.
type Route = shared.Route

// RedisRoutes keeps the expiring route separate from the last accepted
// assignment. Absence is a cache miss, never proof of a closed connection.
type RedisRoutes struct {
	Client *redis.Client
	// RefreshInterval defaults to one third of the route's lifetime.
	RefreshInterval time.Duration
}

// Publish registers an accepted Hello or refreshes its route. A false result
// without an error means the connection is no longer eligible to forward.
func (d RedisRoutes) Publish(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r Route) (bool, error) {
	n, err := d.change(ctx, tenant, workspace, "publish", r)
	return n != 0, err
}

// Remove fences a disconnected holder without displacing its successor.
func (d RedisRoutes) Remove(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r Route) error {
	_, err := d.change(ctx, tenant, workspace, "close", r)
	return err
}

// Revoke also prevents registration by a delayed Hello using this credential.
func (d RedisRoutes) Revoke(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, cred domain.CredentialID) error {
	_, err := d.change(ctx, tenant, workspace, "revoke", Route{Credential: cred})
	return err
}

// Lookup returns the routing hint for a single tenant and Workspace. The
// recipient must still check the exact connection before forwarding.
func (d RedisRoutes) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (Route, bool, error) {
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		return Route{}, false, err
	}
	fields, err := raw.Do(ctx, raw.B().Hgetall().Key(d.keys(tenant, workspace)[0]).Build()).AsStrMap()
	if err != nil || len(fields) == 0 {
		return Route{}, false, err
	}
	pos := fields["position"]
	if len(pos) != 40 {
		return Route{}, false, errInvalidRoute
	}
	start, e1 := strconv.ParseUint(pos[:20], 10, 64)
	epoch, e2 := strconv.ParseUint(pos[20:], 10, 64)
	holder, e3 := uuid.Parse(fields["holder"])
	cred, e4 := domain.ParseCredentialID(fields["credential"])
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || start == 0 || epoch == 0 || holder == uuid.Nil() || cred.IsZero() {
		return Route{}, false, errInvalidRoute
	}
	return Route{Holder: holder, Credential: cred, Start: start, Epoch: epoch}, true, nil
}

// Maintain refreshes an adopted connection until it is closed or replaced.
// The caller ends the connection on error and removes it after this returns.
// A repaired route needs a fresh check for kills requested during the gap.
func (d RedisRoutes) Maintain(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r Route, repaired func()) error {
	interval := d.RefreshInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	return d.refresh(ctx, tenant, workspace, r, repaired, ticker.C)
}

func (d RedisRoutes) keys(tenant uuid.UUID, workspace public.WorkspaceID) []string {
	base := d.Client.Key("workspace:{" + tenant.String() + ":" + workspace.String() + "}:")
	return []string{base + "route", base + "history"}
}

func (d RedisRoutes) change(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, op string, r Route) (int64, error) {
	if tenant == uuid.Nil() || workspace.IsZero() || r.Credential.IsZero() || (op != "revoke" && (r.Holder == uuid.Nil() || r.Start == 0 || r.Epoch == 0)) {
		return 0, errInvalidRoute
	}
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		return 0, err
	}
	position := fmt.Sprintf("%020d%020d", r.Start, r.Epoch)
	return changeRoute.Exec(ctx, raw, d.keys(tenant, workspace), []string{op, r.Credential.String(), position, r.Holder.String()}).AsInt64()
}

func (d RedisRoutes) refresh(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r Route, repaired func(), ticks <-chan time.Time) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
		}
		n, err := d.change(ctx, tenant, workspace, "publish", r)
		if err != nil {
			return err
		}
		if n == 0 {
			return errConnectionClosed
		}
		if n == 2 {
			repaired()
		}
	}
}
