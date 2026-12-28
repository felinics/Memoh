// Package routing maintains expiring daemon routes and their assignment fences.
package routing

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	refreshRoute   = "refresh"
	advertiseRoute = "advertise"
)

// Compare fixed-width decimal positions as strings. Lua numbers cannot
// distinguish consecutive epochs above 2^53. A close fences delayed refreshes
// of the exact assignment even when the route itself has already expired.
var changeRoute = rueidis.NewLuaScript(`
local route, history = KEYS[1], KEYS[2]
local op, cred, pos, holder = ARGV[1], ARGV[2], ARGV[3], ARGV[4]
local fresh, checked, snapshot = ARGV[5], ARGV[6], ARGV[7]
local previous, assignment, fence = unpack(redis.call('HMGET', history, 'position', 'owner', 'fence'))
local current, active, activeHolder = unpack(redis.call('HMGET', route, 'position', 'credential', 'holder'))
if op == 'revoke' then
  -- Invalidate every outstanding database read, even for an empty table.
  -- A late notification must not remove another credential's assignment.
  redis.call('HSET', history, 'fence', fresh)
  if active == cred and (not previous or current > previous) then
    redis.call('HSET', history, 'position', current, 'owner', '')
  elseif assignment and string.sub(assignment, 1, #cred + 1) == cred .. '/' then
    redis.call('HSET', history, 'owner', '')
  end
  if active == cred then redis.call('DEL', route) end
  return 1
end
local owner = cred .. '/' .. holder
-- A surviving route can reject a stale or conflicting writer, but cannot
-- establish its own history. It may predate a committed revocation.
if current and pos < current then return 0 end
if current == pos and (active ~= cred or activeHolder ~= holder) then
  return 0
end
-- Remove the exact live hint even if history already closed or replaced it.
if op == 'close' and current == pos then redis.call('DEL', route) end
if previous and (pos < previous or (pos == previous and assignment ~= owner)) then
  return 0
end
if op == 'close' then
  if previous ~= pos and current ~= pos then return 0 end
  redis.call('HSET', history, 'position', pos, 'owner', '')
  return 1
end
-- At the same position the three identity fields already match. Only a
-- snapshot may accompany them. Recheck the source before repairing the hash.
local changed = current ~= pos or
  redis.call('HLEN', route) ~= 3 + redis.call('HEXISTS', route, 'snapshot')
-- Only the adopted owner can attach a snapshot. Never recreate or renew a
-- route here, even if a delayed advertisement arrives after expiry.
if op == 'advertise' then
  if changed or previous ~= pos then return 0 end
  redis.call('HSET', route, 'snapshot', snapshot)
  return 1
end
-- Both keys must independently agree before a machine can renew directly.
local verify = changed or previous ~= pos
if verify and (not fence or fence == '') then
  redis.call('HSET', history, 'fence', fresh)
  return fresh
end
if verify and fence ~= checked then return fence end
if not previous or pos > previous then
  redis.call('HSET', history, 'position', pos, 'owner', owner)
end
if changed then
  redis.call('DEL', route)
  redis.call('HSET', route, 'position', pos, 'credential', cred, 'holder', holder)
end
redis.call('EXPIRE', route, 60)
if changed then return 2 end
return 1
`)

var errInvalidRoute = errors.New("workspace link: invalid route")

// Table keeps the expiring route separate from the last accepted
// assignment. Absence is a cache miss, never proof of a closed connection.
type Table struct {
	Client *redis.Client
	// MachineCurrent verifies the credential and accepted Hello in one
	// tenant transaction. Required for all machine publishers.
	MachineCurrent func(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) (bool, error)
	// RefreshInterval defaults to one third of the route's lifetime.
	RefreshInterval time.Duration
}

// Publish registers an accepted Hello. The caller must confirm it with
// AdoptCurrent after publication and remove the route if adoption fails.
func (d Table) Publish(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route) (bool, error) {
	n, err := d.change(ctx, tenant, workspace, "publish", r, "")
	return n != 0, err
}

// Advertise records discovery metadata only after local adoption. The
// expiring route owns the snapshot; persistent history never contains it.
func (d Table) Advertise(ctx context.Context, m shared.Machine) error {
	if m.Environment.Availability != public.Online {
		return errInvalidRoute
	}
	snapshot, err := json.Marshal(m)
	if err != nil {
		return err
	}
	n, err := d.change(ctx, m.Tenant, m.Workspace, advertiseRoute, m.Route(), string(snapshot))
	if err == nil && n == 0 {
		return connections.ErrConnectionClosed
	}
	return err
}

// Remove fences a disconnected holder without displacing its successor.
func (d Table) Remove(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route) error {
	_, err := d.change(ctx, tenant, workspace, "close", r, "")
	return err
}

// Revoke must follow a committed revocation. Its fence invalidates earlier
// checks as long as Redis retains the write.
func (d Table) Revoke(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, cred domain.CredentialID) error {
	_, err := d.change(ctx, tenant, workspace, "revoke", shared.Route{Credential: cred}, "")
	return err
}

// Lookup returns the routing hint for a single tenant and Workspace. The
// recipient must still check the exact connection before forwarding.
func (d Table) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Route, bool, error) {
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		return shared.Route{}, false, err
	}
	fields, err := raw.Do(ctx, raw.B().Hgetall().Key(d.keys(tenant, workspace)[0]).Build()).AsStrMap()
	if err != nil || len(fields) == 0 {
		return shared.Route{}, false, err
	}
	r, err := decodeRoute(fields)
	return r, err == nil, err
}

func decodeRoute(fields map[string]string) (shared.Route, error) {
	pos := fields["position"]
	if len(pos) != 40 {
		return shared.Route{}, errInvalidRoute
	}
	for field := range fields {
		switch field {
		case "position", "credential", "holder", "snapshot":
		default:
			return shared.Route{}, errInvalidRoute
		}
	}
	start, startErr := strconv.ParseUint(pos[:20], 10, 64)
	epoch, epochErr := strconv.ParseUint(pos[20:], 10, 64)
	holder, holderErr := uuid.Parse(fields["holder"])
	credential, credentialErr := domain.ParseCredentialID(fields["credential"])
	r := shared.Route{Holder: holder, Credential: credential, Start: start, Epoch: epoch}
	if startErr != nil || epochErr != nil || holderErr != nil || credentialErr != nil || !r.ValidForward() {
		return shared.Route{}, errInvalidRoute
	}
	return r, nil
}

// LookupPage pipelines the route and its fence for each visible workspace.
// A failed read or mismatched snapshot is unknown, not a negative lookup.
func (d Table) LookupPage(ctx context.Context, tenant uuid.UUID, ids []public.WorkspaceID) map[public.WorkspaceID]shared.Machine {
	if d.Client == nil || tenant == uuid.Nil() || len(ids) == 0 {
		return nil
	}
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		return nil
	}
	cmds := make(rueidis.Commands, 0, 2*len(ids))
	for _, id := range ids {
		for _, key := range d.keys(tenant, id) {
			cmds = append(cmds, raw.B().Hgetall().Key(key).Build())
		}
	}
	replies := raw.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return nil
	}
	page := make(map[public.WorkspaceID]shared.Machine, len(ids))
	for i, id := range ids {
		fields, routeErr := replies[2*i].AsStrMap()
		history, historyErr := replies[2*i+1].AsStrMap()
		if routeErr != nil || historyErr != nil {
			continue
		}
		if len(fields) == 0 {
			page[id] = shared.Machine{Tenant: tenant, Workspace: id, Environment: public.EnvironmentInfo{Availability: public.Offline}}
			continue
		}
		if m, ok := readSnapshot(tenant, id, fields, history); ok {
			page[id] = m
		}
	}
	return page
}

func readSnapshot(tenant uuid.UUID, id public.WorkspaceID, fields, history map[string]string) (shared.Machine, bool) {
	owner := fields["credential"] + "/" + fields["holder"]
	if history["position"] != fields["position"] || history["owner"] != owner {
		return shared.Machine{}, false
	}
	r, err := decodeRoute(fields)
	var m shared.Machine
	if err != nil || json.Unmarshal([]byte(fields["snapshot"]), &m) != nil || m.Tenant != tenant || m.Workspace != id ||
		m.Route() != r || m.Environment.Availability != public.Online {
		return shared.Machine{}, false
	}
	return m, true
}

// Current checks the entire selected assignment without picking a replacement.
// A missing or unreadable hint never authorizes delivery.
func (d Table) Current(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, target shared.Route) bool {
	if d.Client == nil {
		return false
	}
	route, found, err := d.Lookup(ctx, tenant, workspace)
	return err == nil && found && route == target
}

// Maintain refreshes an adopted connection until it is closed or replaced.
// The caller ends the connection on error and removes it after this returns.
// Each successful renewal reports whether it also repaired the route table.
func (d Table) Maintain(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route, renewed func(repaired bool)) error {
	interval := d.RefreshInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	return d.refresh(ctx, tenant, workspace, r, renewed, ticker.C)
}

func (d Table) keys(tenant uuid.UUID, workspace public.WorkspaceID) []string {
	base := d.Client.Key("workspace:{" + tenant.String() + ":" + workspace.String() + "}:")
	return []string{base + "route", base + "history"}
}

func (d Table) validChange(tenant uuid.UUID, workspace public.WorkspaceID, op string, r shared.Route) bool {
	if d.Client == nil || tenant == uuid.Nil() || workspace.IsZero() {
		return false
	}
	switch op {
	case "revoke":
		return !r.Credential.IsZero()
	case "close", advertiseRoute:
		return r.ValidForward()
	case "publish", refreshRoute:
		return r.ValidForward() && d.MachineCurrent != nil
	default:
		return false
	}
}

func (d Table) change(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, op string, r shared.Route, snapshot string) (int64, error) {
	if !d.validChange(tenant, workspace, op, r) {
		return 0, errInvalidRoute
	}
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		return 0, err
	}
	position := fmt.Sprintf("%020d%020d", r.Start, r.Epoch)
	credential := r.Credential.String()
	keys := d.keys(tenant, workspace)
	refresh := op == refreshRoute
	var checked string
	for {
		// Never reuse a version when history disappears between the read
		// and the write. A changed fence requires a fresh database check.
		args := []string{op, credential, position, r.Holder.String(), rand.Text(), checked, snapshot}
		reply, err := changeRoute.Exec(ctx, raw, keys, args).ToMessage()
		if err != nil {
			return 0, err
		}
		if reply.IsInt64() {
			n, readErr := reply.ToInt64()
			if readErr == nil && refresh && checked != "" && n > 0 {
				// Failover can restore even the checked fence. Confirm the
				// write before reporting a renewal to the holder.
				if ok, checkErr := d.checkMachine(ctx, tenant, workspace, r, refresh); !ok {
					return 0, checkErr
				}
			}
			return n, readErr
		}
		checked, err = reply.ToString()
		if err != nil || checked == "" {
			return 0, errInvalidRoute
		}
		ok, err := d.checkMachine(ctx, tenant, workspace, r, refresh)
		if !ok {
			return 0, err
		}
	}
}

// A restored hint may already be visible before the first check. On either
// failed renewal check remove only this connection, never a successor.
func (d Table) checkMachine(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route, refresh bool) (bool, error) {
	ok, err := d.MachineCurrent(ctx, tenant, workspace, r)
	if err == nil && ok {
		return true, nil
	}
	if !refresh {
		return false, err
	}
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return false, errors.Join(err, d.Remove(removeCtx, tenant, workspace, r))
}

func (d Table) refresh(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route, renewed func(repaired bool), ticks <-chan time.Time) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
		}
		n, err := d.change(ctx, tenant, workspace, refreshRoute, r, "")
		if err != nil {
			return err
		}
		if n == 0 {
			return connections.ErrConnectionClosed
		}
		renewed(n == 2)
	}
}
