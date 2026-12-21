package redis

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/redis/rueidis"
)

// TrackedKeyCountForTest reports the current tracked key cardinality of MemoryRateLimiter.
func (m *MemoryRateLimiter) TrackedKeyCountForTest() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// OpenWithDialerForTest initializes a Client using the production Open pipeline with a custom Dialer.
func OpenWithDialerForTest(
	cfg Config,
	dialer func(ctx context.Context, network, addr string) (net.Conn, error),
) (*Client, error) {
	return openWithDialer(cfg, dialer)
}

// TLSConfigForTest returns the resolved TLS configuration for test assertions.
func (c *Client) TLSConfigForTest() *tls.Config {
	return c.tlsCfg
}

// RueidisOptionForTest returns the ClientOption constructed by production newRueidisClient setup.
func (c *Client) RueidisOptionForTest() rueidis.ClientOption {
	return c.buildRueidisOption()
}

// SetClockForTest overrides the clock function used for retry-backoff reset and warning throttle windows.
func (c *Client) SetClockForTest(fn func() time.Time) {
	c.now = fn
}
