package store

import (
	"context"
	"strconv"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// FramePageSize bounds a read. A shorter page has reached the stream tail
// and checked the receipt in the same snapshot.
const FramePageSize = framePageSize

// Field order is not part of the stream contract. The delivery survives the
// receipt and lets a reader or writer verify a retained stream without a write.
const streamDelivery = receiptDelivery + `
local function frameFields(row)
  local fields, delivery, payload = row[2]
  for i = 1, #fields, 2 do
    if fields[i] == "delivery" then delivery = fields[i + 1] end
    if fields[i] == "payload" then payload = fields[i + 1] end -- ignore other fields
  end
  return delivery, payload
end
local function matchesDelivery(key, streamKey, delivery)
  local status = checkDelivery(key, delivery)
  if status ~= "missing" or not streamKey then return status ~= "mismatch" end
  local last = redis.call("XREVRANGE", streamKey, "+", "-", "COUNT", 1)[1]
  if not last then return true end
  local first = redis.call("XRANGE", streamKey, "-", "+", "COUNT", 1)[1]
  return frameFields(first) == delivery and frameFields(last) == delivery
end
`

// A pending submission has no current owner yet. A mismatched owner must not
// fall back to waiting for another submission with the same ID.
const streamOwner = sessionKeyBindings + streamDelivery + `
local function streamDeliveryFor(id)
  local current, scope, delivery, mismatch = unpack(redis.call("HMGET", state,
    "current", "current_scope", "current_delivery", "current_stream_mismatched"))
  if current ~= id or scope ~= "client" then return nil end
  if mismatch == "1" or not delivery or delivery == "" then return false end
  return matchesDelivery(receipt, stream, delivery) and delivery
end
`

var (
	// The stream belongs to the unfinished execution, not to a single lease.
	// Active appends bound length and refresh finite backstop TTLs; Finish converges
	// stream and receipt expiry to the post-completion retention window.
	appendFrame = rueidis.NewLuaScript(requireRunning + ownerDelivery + `
if redis.call("HGET", state, "current") ~= ARGV[2] or
   redis.call("HGET", state, "current_scope") ~= "client" then return -1 end
local delivery = redis.call("HGET", state, "current_delivery")
if ownerMismatch(receipt, stream, delivery) then return -5 end
local firstID
for i = 3, #ARGV do
  local id = redis.call("XADD", stream, "MAXLEN", "~", ` + maxStreamLen + `, "*", "payload", ARGV[i], "delivery", delivery)
  firstID = firstID or id
end
redis.call("HSETNX", receipt, "delivery", delivery)
redis.call("HSETNX", receipt, "stream_first", firstID)
refreshTTL(stream)
refreshTTL(state)
refreshTTL(receipt)
redis.call("PUBLISH", state, "")
return 1
`)

	readFrames = rueidis.NewLuaScript(streamOwner + controlHeader + `
local owner, clock, code, notice, delivery = unpack(redis.call("HMGET", receipt, "alias", "clock", "code", "notice", "delivery"))
if owner then return {owner} end
if not clock then delivery = streamDeliveryFor(ARGV[4]) end
if not clock and delivery == false then return {} end
if delivery == nil then
  -- Before Ack the caller can wait for its exact delivery but owns no frames.
  for _, entry in ipairs(redis.call("LRANGE", controls, 0, -1)) do
    local scope, id, delivery = parseHeader(entry)
    if scope == "client" and id == ARGV[4] and checkDelivery(receipt, delivery) == "matched" then
      return {"", "", ""}
    end -- exact pending delivery
  end
  return {}
end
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
  if clock then page = {clock, code, notice or ""} end
else
  rows[#rows] = nil
end
for _, row in ipairs(rows) do
  local frameDelivery, payload = frameFields(row)
  if not delivery or frameDelivery ~= delivery or not payload then return {} end
  page[#page + 1] = row[1]
  page[#page + 1] = payload
end
return page
`)

	readStreamTail = rueidis.NewLuaScript(streamOwner + `
local delivery = streamDeliveryFor(ARGV[1])
if not delivery then return {} end
local startCommit = redis.call("HGET", state, "stream_start_commit_index")
local rows = redis.call("XREVRANGE", stream, "+", "-", "COUNT", 1)
local payload = ""
local hasFrame = "0"
if #rows > 0 then
  local frameDelivery, value = frameFields(rows[1])
  if frameDelivery ~= delivery or not value then return {} end
  payload = value
  hasFrame = "1"
end
if startCommit and startCommit ~= "" then
  return {"1", startCommit, hasFrame, payload}
end
return {"0", "", hasFrame, payload}
`)
)

// StreamTail captures the latest emitted turn-stream frame payload alongside the
// customer stream's recorded opening PG commit index (when set on Ack).
type StreamTail struct {
	Payload             string
	HasFrame            bool
	StartCommitIndex    int64
	HasStartCommitIndex bool
}

func (s *TurnStore) Append(ctx context.Context, l TurnLease, messageID, payload string) error {
	return s.AppendBatch(ctx, l, messageID, payload)
}

// AppendBatch checks the lease and delivery once and publishes one notification.
func (s *TurnStore) AppendBatch(ctx context.Context, l TurnLease, messageID string, payloads ...string) error {
	if len(payloads) == 0 {
		return nil
	}
	if messageID == "" {
		return ErrTurnConflict
	}
	args := make([]string, 0, 2+len(payloads))
	args = append(args, l.Token, messageID)
	args = append(args, payloads...)
	_, err := status(s.run(ctx, l.TurnKey, appendFrame, messageID, args...))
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
	read := func(id string) ([]string, error) {
		return s.run(ctx, key, readFrames, id, start, strconv.Itoa(framePageSize), after, id).AsStrSlice()
	}
	page, err := read(messageID)
	if err == nil && len(page) == 1 {
		// Join may have happened after the watcher subscribed. The owner is
		// always a direct ID; declare its keys explicitly for Redis Cluster.
		messageID = page[0]
		page, err = read(messageID)
	}
	if err != nil {
		return TurnPage{}, mapTurnErr(err)
	}
	if len(page) <= 1 {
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

// ReadStreamTail returns the acknowledged client's last frame and opening PG
// index. A missing or mismatched owner has no usable stream for recovery.
func (s *TurnStore) ReadStreamTail(ctx context.Context, key TurnKey, messageID string) (StreamTail, error) {
	if s == nil || s.client == nil || messageID == "" {
		return StreamTail{}, nil
	}
	fields, err := s.run(ctx, key, readStreamTail, messageID, messageID).AsStrSlice()
	if err != nil {
		return StreamTail{}, mapTurnErr(err)
	}
	if len(fields) == 0 {
		return StreamTail{}, nil
	}
	if len(fields) != 4 {
		return StreamTail{}, mapTurnErr(errReply)
	}
	out := StreamTail{
		HasFrame: fields[2] == "1" && fields[3] != "",
		Payload:  fields[3],
	}
	if fields[0] == "1" {
		start, parseErr := strconv.ParseInt(fields[1], 10, 64)
		if parseErr != nil {
			return StreamTail{}, mapTurnErr(parseErr)
		}
		out.StartCommitIndex = start
		out.HasStartCommitIndex = true
	}
	return out, nil
}
