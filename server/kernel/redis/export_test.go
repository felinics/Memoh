package redis

// TrackedKeyCountForTest reports the current tracked key cardinality of MemoryRateLimiter.
func (m *MemoryRateLimiter) TrackedKeyCountForTest() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}
