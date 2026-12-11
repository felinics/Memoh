package telemetrytest

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
)

var _ slog.Handler = (*LogCapture)(nil)

// LogRecord stores a single structured log entry captured by LogCapture with flattened attribute keys.
type LogRecord struct {
	// Level is the severity level of the captured record.
	Level slog.Level
	// Message is the log message string.
	Message string
	// Attrs maps flattened attribute keys (joining nested groups with ".") to resolved values.
	Attrs map[string]any
}

// LogCapture is a concurrency-safe slog.Handler that records all emitted log records in memory.
// Handlers derived via WithAttrs or WithGroup share the same underlying record store.
type LogCapture struct {
	store  *logCaptureStore
	groups []string
	pre    []logAttrGroup
}

type logCaptureStore struct {
	mu      sync.Mutex
	records []LogRecord
}

type logAttrGroup struct {
	groups []string
	attrs  []slog.Attr
}

// NewLogCapture constructs an empty in-memory LogCapture handler.
func NewLogCapture() *LogCapture {
	return &LogCapture{
		store: &logCaptureStore{},
	}
}

// Logger returns a *slog.Logger backed by this LogCapture handler.
func (c *LogCapture) Logger() *slog.Logger {
	return slog.New(c)
}

// Enabled always reports true so tests capture records at every log severity level.
func (c *LogCapture) Enabled(context.Context, slog.Level) bool {
	return true
}

// Handle flattens pre-attached and record attributes (including nested groups) and appends the record.
func (c *LogCapture) Handle(_ context.Context, r slog.Record) error {
	if c == nil || c.store == nil {
		return nil
	}

	attrs := make(map[string]any)
	for _, grp := range c.pre {
		prefix := strings.Join(grp.groups, ".")
		for _, a := range grp.attrs {
			flattenAttr(attrs, prefix, a)
		}
	}

	recPrefix := strings.Join(c.groups, ".")
	r.Attrs(func(a slog.Attr) bool {
		flattenAttr(attrs, recPrefix, a)
		return true
	})

	c.store.mu.Lock()
	c.store.records = append(c.store.records, LogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	c.store.mu.Unlock()
	return nil
}

// WithAttrs returns a derived LogCapture sharing the same record store with attrs bound to the current group path.
func (c *LogCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	if c == nil || len(attrs) == 0 {
		return c
	}

	nextPre := make([]logAttrGroup, len(c.pre)+1)
	copy(nextPre, c.pre)
	nextPre[len(c.pre)] = logAttrGroup{
		groups: slices.Clone(c.groups),
		attrs:  slices.Clone(attrs),
	}

	return &LogCapture{
		store:  c.store,
		groups: slices.Clone(c.groups),
		pre:    nextPre,
	}
}

// WithGroup returns a derived LogCapture sharing the same record store with name appended to the active group path.
func (c *LogCapture) WithGroup(name string) slog.Handler {
	if c == nil || name == "" {
		return c
	}

	nextGroups := make([]string, len(c.groups)+1)
	copy(nextGroups, c.groups)
	nextGroups[len(c.groups)] = name

	return &LogCapture{
		store:  c.store,
		groups: nextGroups,
		pre:    slices.Clone(c.pre),
	}
}

// Records returns a defensive snapshot of all captured log records in emission order.
func (c *LogCapture) Records() []LogRecord {
	if c == nil || c.store == nil {
		return nil
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()

	out := make([]LogRecord, len(c.store.records))
	for i, rec := range c.store.records {
		out[i] = LogRecord{
			Level:   rec.Level,
			Message: rec.Message,
			Attrs:   maps.Clone(rec.Attrs),
		}
	}
	return out
}

// HasMessage reports whether any captured log record has Message equal to msg.
func (c *LogCapture) HasMessage(msg string) bool {
	if c == nil || c.store == nil {
		return false
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()

	for _, rec := range c.store.records {
		if rec.Message == msg {
			return true
		}
	}
	return false
}

// CountLevel returns the number of captured log records with Level equal to level.
func (c *LogCapture) CountLevel(level slog.Level) int {
	if c == nil || c.store == nil {
		return 0
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()

	var count int
	for _, rec := range c.store.records {
		if rec.Level == level {
			count++
		}
	}
	return count
}

// Reset discards all captured log records from the shared store.
func (c *LogCapture) Reset() {
	if c == nil || c.store == nil {
		return
	}
	c.store.mu.Lock()
	c.store.records = nil
	c.store.mu.Unlock()
}

func flattenAttr(dst map[string]any, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		groupAttrs := a.Value.Group()
		if len(groupAttrs) == 0 {
			return
		}
		nextPrefix := prefix
		if a.Key != "" {
			nextPrefix = joinAttrKey(prefix, a.Key)
		}
		for _, child := range groupAttrs {
			flattenAttr(dst, nextPrefix, child)
		}
		return
	}
	dst[joinAttrKey(prefix, a.Key)] = a.Value.Any()
}

func joinAttrKey(prefix, key string) string {
	if prefix == "" {
		return key
	}
	if key == "" {
		return prefix
	}
	return prefix + "." + key
}
