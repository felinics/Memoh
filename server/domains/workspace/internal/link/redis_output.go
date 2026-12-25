package link

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// Cache I/O must leave time for the daemon to answer a miss and for the
// connection to process its other messages.
const outputTimeout = 500 * time.Millisecond

// The first byte records whether sealing already refreshed this prefix.
// One key keeps the flag and the bytes together through expiry and eviction.
var appendOutput = rueidis.NewLuaScript(`
local key, offset, data = KEYS[1], ARGV[1], ARGV[2]
local length = math.max(0, redis.call('STRLEN', key) - 1)
if offset ~= tostring(length) or #data == 0 or length + #data > tonumber(ARGV[3]) then
  return {0, length}
end
if length == 0 then
  redis.call('SET', key, '0' .. data, 'PX', ARGV[4])
else
  redis.call('APPEND', key, data)
  redis.call('PEXPIRE', key, ARGV[4])
end
return {1, length + #data}
`)

var sealOutput = rueidis.NewLuaScript(`
local function seal(key)
  if redis.call('GETRANGE', key, 0, 0) ~= '0' then return end
  redis.call('SETRANGE', key, 0, '1')
  redis.call('PEXPIRE', key, ARGV[1])
end
seal(KEYS[1])
seal(KEYS[2])
return 1
`)

// RedisOutput caches one independently evictable string per channel.
type RedisOutput struct{ client *redis.Client }

// NewRedisOutput requires a dedicated output client, separate from routing.
// The caller owns the client and sets its deployment key prefix.
func NewRedisOutput(client *redis.Client) *RedisOutput { return &RedisOutput{client: client} }

// Read fetches only the requested bytes. GETRANGE has an inclusive end and
// the first file byte is at index one, after the seal flag.
func (o *RedisOutput) Read(ctx context.Context, term domain.Terminal, ch domain.Channel, offset, limit int64) []byte {
	if offset < 0 || offset >= channelBytes || limit <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, outputTimeout)
	defer cancel()
	raw, err := o.client.Raw(ctx)
	if err != nil {
		return nil
	}
	end := offset + min(limit, channelBytes-offset)
	data, err := raw.Do(ctx, raw.B().Getrange().Key(o.key(term, ch)).Start(offset+1).End(end).Build()).ToString()
	if err != nil || len(data) == 0 {
		return nil
	}
	return []byte(data)
}

// Append checks and extends the prefix in a single Redis operation. A
// failed request has no known length, so the daemon must retry the chunk.
func (o *RedisOutput) Append(ctx context.Context, term domain.Terminal, ch domain.Channel, offset int64, data []byte) (bool, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, outputTimeout)
	defer cancel()
	raw, err := o.client.Raw(ctx)
	if err != nil {
		return false, 0, err
	}
	if len(data) > channelBytes {
		// An empty chunk queries the length without sending oversized data.
		data = nil
	}
	args := []string{
		strconv.FormatInt(offset, 10), string(data),
		strconv.Itoa(channelBytes), strconv.FormatInt(outputTTL.Milliseconds(), 10),
	}
	result, err := appendOutput.Exec(ctx, raw, []string{o.key(term, ch)}, args).AsIntSlice()
	if err != nil {
		return false, 0, err
	}
	if len(result) != 2 || result[1] < 0 || result[1] > channelBytes {
		return false, 0, errors.New("workspace link: invalid cached output length")
	}
	return result[0] == 1, result[1], nil
}

// The final event has already committed. An unavailable cache may expire
// sooner, but cannot change the event acknowledgement.
func (o *RedisOutput) seal(ctx context.Context, term domain.Terminal) {
	ctx, cancel := context.WithTimeout(ctx, outputTimeout)
	defer cancel()
	raw, err := o.client.Raw(ctx)
	if err != nil {
		return
	}
	keys := []string{o.key(term, domain.ChannelStdout), o.key(term, domain.ChannelStderr)}
	_ = sealOutput.Exec(ctx, raw, keys, []string{strconv.FormatInt(outputTTL.Milliseconds(), 10)}).Error()
}

func (o *RedisOutput) key(term domain.Terminal, ch domain.Channel) string {
	// Seal both channels in a single slot.
	return o.client.Key("workspace:output:{" + term.TenantID.String() + ":" + term.WorkspaceID.String() + ":" + term.ID.String() + "}:" + string(ch))
}
