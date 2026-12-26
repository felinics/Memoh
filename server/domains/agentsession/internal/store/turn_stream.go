package store

import (
	"context"
	"strconv"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// FramePageSize is the maximum number of frames returned by a single TurnStore.Read call.
// Any page with fewer than FramePageSize frames is guaranteed to have reached the stream tail
// and checked the receipt atomically in the same Redis Lua snapshot.
const FramePageSize = framePageSize

// The stream belongs to the unfinished execution, not to a single lease.
// Active appends bound length and refresh finite backstop TTLs; Finish converges
// stream and receipt expiry to the post-completion retention window.
var appendFrame = rueidis.NewLuaScript(requireRunning + `
if redis.call("HGET", state, "current") ~= ARGV[2] then return -1 end
local id = redis.call("XADD", stream, "MAXLEN", "~", ` + maxStreamLen + `, "*", "payload", ARGV[3])
redis.call("HSETNX", receipt, "stream_first", id)
refreshTTL(stream)
refreshTTL(state)
refreshTTL(receipt)
redis.call("PUBLISH", state, "")
return 1
`)

var appendFrames = rueidis.NewLuaScript(requireRunning + `
if redis.call("HGET", state, "current") ~= ARGV[2] then return -1 end
local firstID = nil
for i = 3, #ARGV do
  local id = redis.call("XADD", stream, "MAXLEN", "~", ` + maxStreamLen + `, "*", "payload", ARGV[i])
  firstID = firstID or id
end
if firstID then
  redis.call("HSETNX", receipt, "stream_first", firstID)
end
refreshTTL(stream)
refreshTTL(state)
refreshTTL(receipt)
redis.call("PUBLISH", state, "")
return 1
`)

var readFrames = rueidis.NewLuaScript(sessionKeys + `
local cursor = ARGV[3]
local initial = cursor ~= "" and redis.call("HGET", receipt, "stream_first") or false
local oldest = initial and redis.call("XRANGE", stream, "-", "+", "COUNT", 1) or nil
if oldest and (#oldest == 0 or oldest[1][1] ~= initial) and #redis.call("XRANGE", stream, cursor, ARGV[3], "COUNT", 1) == 0 then
  return {}
end
local limit = tonumber(ARGV[2])
local rows = redis.call("XRANGE", stream, ARGV[1], "+", "COUNT", limit + 1)
local page = {"", "", ""}
if #rows <= limit then
  local expected, owner, clock, code, notice = unpack(redis.call("HMGET", receipt, "expected", "alias", "clock", "code", "notice"))
  if owner then return {owner} end
  if not expected and #rows == 0 then return {} end
  if clock then page = {clock, code, notice or ""} end
else
  rows[#rows] = nil
end
for _, row in ipairs(rows) do
  page[#page + 1] = row[1]
  page[#page + 1] = row[2][2]
end
return page
`)

func (s *TurnStore) Append(ctx context.Context, l TurnLease, messageID, payload string) error {
	if messageID == "" {
		return ErrTurnConflict
	}
	_, err := status(s.run(ctx, l.TurnKey, appendFrame, messageID, l.Token, messageID, payload))
	return err
}

// AppendBatch writes multiple stream frames atomically under one lease/stop check and one PUBLISH.
func (s *TurnStore) AppendBatch(ctx context.Context, l TurnLease, messageID string, payloads ...string) error {
	if len(payloads) == 0 {
		return nil
	}
	if len(payloads) == 1 {
		return s.Append(ctx, l, messageID, payloads[0])
	}
	if messageID == "" {
		return ErrTurnConflict
	}
	args := make([]string, 0, 2+len(payloads))
	args = append(args, l.Token, messageID)
	args = append(args, payloads...)
	_, err := status(s.run(ctx, l.TurnKey, appendFrames, messageID, args...))
	return err
}

// Read checks the receipt in the same snapshot as the last page. Only an empty
// page with a pending receipt can wait for another signal, including before Ack.
func (s *TurnStore) Read(ctx context.Context, key TurnKey, messageID, after string) (TurnPage, error) {
	if messageID == "" {
		return TurnPage{}, ErrTurnConflict
	}
	start := "-"
	if after != "" {
		start = "(" + after
	}
	page, err := s.run(ctx, key, readFrames, messageID, start, strconv.Itoa(framePageSize), after).AsStrSlice()
	if err == nil && len(page) == 1 {
		// Join may have happened after the watcher subscribed. The owner is
		// always a direct ID; declare its keys explicitly for Redis Cluster.
		messageID = page[0]
		page, err = s.run(ctx, key, readFrames, messageID, start, strconv.Itoa(framePageSize), after).AsStrSlice()
	}
	if err != nil {
		return TurnPage{}, mapTurnErr(err)
	}
	if len(page) == 0 {
		return TurnPage{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "turn stream unavailable; refresh conversation history")
	}
	if len(page) < 3 || (len(page)-3)%2 != 0 {
		return TurnPage{}, mapTurnErr(errReply)
	}
	out := TurnPage{StreamID: messageID}
	if page[0] != "" {
		clock, err := strconv.ParseInt(page[0], 10, 64)
		if err != nil {
			return TurnPage{}, mapTurnErr(err)
		}
		out.Result = &TurnResult{Clock: clock, Code: page[1], Notice: page[2]}
	}
	page = page[3:]
	out.Frames = make([]TurnFrame, 0, len(page)/2)
	for i := 0; i < len(page); i += 2 {
		out.Frames = append(out.Frames, TurnFrame{Offset: page[i], Payload: page[i+1]})
	}
	return out, nil
}
