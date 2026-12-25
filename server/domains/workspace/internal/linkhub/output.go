package linkhub

import (
	"bytes"
	"container/list"
	"context"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	channelBytes = 1 << 20
	outputTTL    = time.Hour
)

// OutputCache holds contiguous prefixes of the daemon's output files. A miss or
// failed read returns nil. A failed append must not acknowledge a chunk.
type OutputCache interface {
	Read(context.Context, domain.Terminal, domain.Channel, int64, int64) []byte
	Append(context.Context, domain.Terminal, domain.Channel, int64, []byte) (bool, int64, error)
	Seal(context.Context, domain.Terminal)
}

type outputKey struct {
	tenantID    uuid.UUID
	workspaceID public.WorkspaceID
	terminalID  domain.TerminalID
	channel     domain.Channel
}

type prefix struct {
	key       outputKey
	data      []byte
	expiresAt time.Time
	sealed    bool
}

// MemoryOutput caches only contiguous file prefixes. Whole channels expire
// in the same order in which they were last extended or sealed.
type MemoryOutput struct {
	mu          sync.Mutex
	channels    map[outputKey]*list.Element
	order       list.List
	timer       *time.Timer
	allocated   int
	maxBytes    int
	maxChannels int
}

func keyFor(term domain.Terminal, ch domain.Channel) outputKey {
	return outputKey{term.TenantID, term.WorkspaceID, term.ID, ch}
}

// NewMemoryOutput bounds both the buffer space and the number of small entries.
func NewMemoryOutput() *MemoryOutput {
	return &MemoryOutput{channels: make(map[outputKey]*list.Element), maxBytes: 64 << 20, maxChannels: 4096}
}

// Read returns a copy of the cached part of the requested range, or nil if
// the daemon must be queried at offset. Reads never extend the lifetime.
func (o *MemoryOutput) Read(_ context.Context, term domain.Terminal, ch domain.Channel, offset, limit int64) []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.evict(time.Now())
	e := o.channels[keyFor(term, ch)]
	if e == nil || offset < 0 || limit <= 0 {
		return nil
	}
	data := prefixOf(e).data
	if offset >= int64(len(data)) {
		return nil
	}
	return bytes.Clone(data[offset : offset+min(limit, int64(len(data))-offset)])
}

// Append accepts a whole chunk only at the exact end of the prefix. Both
// push and read-back use this operation so racing copies cannot both append.
func (o *MemoryOutput) Append(_ context.Context, term domain.Terminal, ch domain.Channel, offset int64, data []byte) (bool, int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	o.evict(now)
	key := keyFor(term, ch)
	e := o.channels[key]
	var length int
	if e != nil {
		length = len(prefixOf(e).data)
	}
	if offset != int64(length) || len(data) == 0 || len(data) > channelBytes-length {
		return false, int64(length), nil
	}
	if e == nil {
		e = o.order.PushBack(&prefix{key: key})
		o.channels[key] = e
	}
	p := prefixOf(e)
	o.allocated -= cap(p.data)
	p.data = append(p.data, data...)
	o.allocated += cap(p.data)
	p.expiresAt = now.Add(outputTTL)
	o.order.MoveToBack(e)
	o.evict(now)
	if o.timer == nil {
		o.timer = time.AfterFunc(time.Until(p.expiresAt), o.expire)
	}
	return true, int64(len(p.data)), nil
}

// Seal refreshes live entries once after the matching final event commits.
// Late chunks can still extend the prefix after the terminal has exited.
func (o *MemoryOutput) Seal(_ context.Context, term domain.Terminal) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	o.evict(now)
	for _, ch := range []domain.Channel{domain.ChannelStdout, domain.ChannelStderr} {
		if e := o.channels[keyFor(term, ch)]; e != nil {
			p := prefixOf(e)
			if !p.sealed {
				p.sealed = true
				p.expiresAt = now.Add(outputTTL)
				o.order.MoveToBack(e)
			}
		}
	}
}

// A single timer releases expired output even while the service is idle.
// Appending and sealing can only move the earliest deadline later.
func (o *MemoryOutput) expire() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.evict(time.Now())
	if e := o.order.Front(); e != nil {
		o.timer.Reset(time.Until(prefixOf(e).expiresAt))
	} else {
		o.timer = nil
	}
}

func (o *MemoryOutput) evict(now time.Time) {
	for e := o.order.Front(); e != nil; e = o.order.Front() {
		p := prefixOf(e)
		if now.Before(p.expiresAt) && o.allocated <= o.maxBytes && o.order.Len() <= o.maxChannels {
			return
		}
		delete(o.channels, p.key)
		o.allocated -= cap(p.data)
		o.order.Remove(e)
	}
}

// The only values added to order are non-nil channel prefixes.
func prefixOf(e *list.Element) *prefix {
	p, ok := e.Value.(*prefix)
	if !ok {
		panic("workspace linkhub: invalid output cache entry")
	}
	return p
}
