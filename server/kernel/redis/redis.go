// Package redis provides a thin, instrumented Redis/Valkey UniversalClient factory with key-prefix helpers.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/extra/redisotel/v9"
	goredis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	defaultRedisAddr        = "127.0.0.1:6379"
	defaultPoolSize         = 32
	defaultMinIdleConns     = 4
	defaultPoolTimeout      = 3 * time.Second
	defaultConnMaxIdleTime  = 5 * time.Minute
	defaultConnMaxLifetime  = 30 * time.Minute
	defaultDialTimeout      = 3 * time.Second
	defaultReadTimeout      = 2 * time.Second
	defaultWriteTimeout     = 2 * time.Second
	defaultMaxRetries       = 2
	subscribeInitialBackoff = 100 * time.Millisecond
	subscribeMaxBackoff     = 5 * time.Second
)

// Config configures Redis/Valkey single-node, Sentinel failover, or Cluster connectivity.
type Config struct {
	// Addrs lists one or more Redis/Sentinel/Cluster host:port endpoints.
	Addrs []string `json:"addrs"`
	// MasterName selects Redis Sentinel failover mode when non-empty.
	MasterName string `json:"master_name,omitzero"`
	// Username supplies the Redis ACL username when authentication is enabled.
	Username string `json:"username,omitzero"`
	// Password supplies the Redis authentication secret.
	Password config.Secret `json:"password,omitzero"`
	// DB selects the logical Redis database index (must be 0 in cluster mode).
	DB int `json:"db,omitzero"`
	// KeyPrefix namespaces keys created via Client.Key.
	KeyPrefix string `json:"key_prefix"`
	// TLSEnabled enables TLS transport encryption to Redis nodes.
	TLSEnabled bool `json:"tls_enabled,omitzero"`
	// TLSServerName overrides the TLS SNI hostname when TLSEnabled is true.
	TLSServerName string `json:"tls_server_name,omitzero"`
	// TLSAllowTLS12 relaxes minimum TLS protocol version from TLS 1.3 to TLS 1.2 for legacy Redis endpoints.
	TLSAllowTLS12 bool `json:"tls_allow_tls12,omitzero"`
	// TLSConfig optionally supplies a base TLS configuration (for example custom RootCAs or client certificates)
	// overlaid with kernel/crypto.ApplyInternalTLS when TLSEnabled is true or TLSConfig is non-nil.
	TLSConfig *tls.Config `json:"-"`
	// PoolSize sets the maximum number of connections per Redis node.
	PoolSize int `json:"pool_size"`
	// MinIdleConns sets the minimum number of idle connections per Redis node.
	MinIdleConns int `json:"min_idle_conns"`
	// PoolTimeout bounds how long callers wait for a pooled Redis connection.
	PoolTimeout time.Duration `json:"pool_timeout"`
	// ConnMaxIdleTime closes idle Redis connections older than this duration.
	ConnMaxIdleTime time.Duration `json:"conn_max_idle_time"`
	// ConnMaxLifetime bounds the maximum lifetime of a Redis connection.
	ConnMaxLifetime time.Duration `json:"conn_max_lifetime"`
	// DialTimeout bounds TCP/TLS connection establishment to Redis.
	DialTimeout time.Duration `json:"dial_timeout"`
	// ReadTimeout bounds Redis socket read operations.
	ReadTimeout time.Duration `json:"read_timeout"`
	// WriteTimeout bounds Redis socket write operations.
	WriteTimeout time.Duration `json:"write_timeout"`
	// MaxRetries sets the retry count for failed Redis commands.
	MaxRetries int `json:"max_retries"`
	// MeterProvider optionally overrides the OTel MeterProvider used for Redis and rate-limit metrics.
	MeterProvider metric.MeterProvider `json:"-"`
	// TracerProvider optionally overrides the OTel TracerProvider used for Redis spans.
	TracerProvider trace.TracerProvider `json:"-"`
	// Logger optionally receives structured warning events for rate-limiter fallbacks and connection issues.
	Logger *slog.Logger `json:"-"`
}

// Client wraps goredis.UniversalClient with explicit namespace prefixing, OTel hooks, and readiness checks.
type Client struct {
	raw           goredis.UniversalClient
	prefix        string
	meterProvider metric.MeterProvider
	logger        *slog.Logger
	metricsOnce   sync.Once
	metricsDone   chan struct{}
}

// DefaultConfig returns production-safe Redis/Valkey connection and pool defaults.
func DefaultConfig() Config {
	return Config{
		Addrs:           []string{defaultRedisAddr},
		PoolSize:        defaultPoolSize,
		MinIdleConns:    defaultMinIdleConns,
		PoolTimeout:     defaultPoolTimeout,
		ConnMaxIdleTime: defaultConnMaxIdleTime,
		ConnMaxLifetime: defaultConnMaxLifetime,
		DialTimeout:     defaultDialTimeout,
		ReadTimeout:     defaultReadTimeout,
		WriteTimeout:    defaultWriteTimeout,
		MaxRetries:      defaultMaxRetries,
	}
}

// Open initializes a single-node, Sentinel, or Cluster Redis UniversalClient with all Config fields
// and OpenTelemetry tracing/metrics wired (raw DB statements disabled to prevent token/OTP leakage).
func Open(cfg Config) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	var tlsCfg *tls.Config
	if cfg.TLSEnabled || cfg.TLSConfig != nil {
		tlsCfg = kcrypto.ApplyInternalTLS(cfg.TLSConfig, kcrypto.TLSOptions{
			AllowTLS12: cfg.TLSAllowTLS12,
			ServerName: cfg.TLSServerName,
		})
	}

	rc := goredis.NewUniversalClient(&goredis.UniversalOptions{
		Addrs:           slices.Clone(cfg.Addrs),
		MasterName:      cfg.MasterName,
		Username:        cfg.Username,
		Password:        cfg.Password.ExposeSecret(),
		DB:              cfg.DB,
		TLSConfig:       tlsCfg,
		PoolSize:        cfg.PoolSize,
		MinIdleConns:    cfg.MinIdleConns,
		PoolTimeout:     cfg.PoolTimeout,
		ConnMaxIdleTime: cfg.ConnMaxIdleTime,
		ConnMaxLifetime: cfg.ConnMaxLifetime,
		DialTimeout:     cfg.DialTimeout,
		ReadTimeout:     cfg.ReadTimeout,
		WriteTimeout:    cfg.WriteTimeout,
		MaxRetries:      cfg.MaxRetries,
	})

	traceOpts := []redisotel.TracingOption{redisotel.WithDBStatement(false)}
	if cfg.TracerProvider != nil {
		traceOpts = append(traceOpts, redisotel.WithTracerProvider(cfg.TracerProvider))
	}
	if err := redisotel.InstrumentTracing(rc, traceOpts...); err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("redis: instrument tracing: %w", err)
	}
	metricsDone := make(chan struct{})
	metricOpts := []redisotel.MetricsOption{
		redisotel.WithCloseChan(metricsDone),
		redisotel.WithSemConvCompliantMetrics(true),
	}
	if cfg.MeterProvider != nil {
		metricOpts = append(metricOpts, redisotel.WithMeterProvider(cfg.MeterProvider))
	}
	if err := redisotel.InstrumentMetrics(rc, metricOpts...); err != nil {
		close(metricsDone)
		_ = rc.Close()
		return nil, fmt.Errorf("redis: instrument metrics: %w", err)
	}

	return &Client{
		raw:           rc,
		prefix:        cfg.KeyPrefix,
		meterProvider: cfg.MeterProvider,
		logger:        cfg.Logger,
		metricsDone:   metricsDone,
	}, nil
}

// Enabled reports whether at least one Redis/Valkey endpoint address is configured.
func (c Config) Enabled() bool {
	return len(c.Addrs) > 0
}

// Validate enforces Redis topology, pool, TLS, and timeout invariants.
func (c Config) Validate() error {
	var errs []error
	c.appendTopologyErrors(&errs)
	c.appendPoolAndTimeoutErrors(&errs)
	return errors.Join(errs...)
}

// ValidateEnv enforces environment-aware Redis transport and endpoint invariants in addition to Validate.
// Outside development (!isDev), loopback/localhost addresses and disabled TLS are rejected.
func (c Config) ValidateEnv(isDev bool) error {
	var errs []error
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	if isDev {
		return errors.Join(errs...)
	}
	c.appendStrictTLSErrors(&errs)
	return errors.Join(errs...)
}

// ValidateOptionalEnv validates Redis only when Addrs is non-empty (allowing zero-Redis in-memory fallback).
// When Addrs is populated, strictTLS controls whether TLS and non-loopback addresses are enforced outside dev.
func (c Config) ValidateOptionalEnv(isDev, strictTLS bool) error {
	if !c.Enabled() {
		return nil
	}
	var errs []error
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	if !isDev && strictTLS {
		c.appendStrictTLSErrors(&errs)
	}
	return errors.Join(errs...)
}

func (c Config) appendStrictTLSErrors(errs *[]error) {
	if !c.TLSEnabled {
		*errs = append(*errs, errors.New("redis: tls_enabled must be true outside dev"))
	}
	for _, addr := range c.Addrs {
		trimmed := strings.TrimSpace(addr)
		if trimmed == "" {
			continue
		}
		if httpclient.IsLoopbackOrUnspecifiedHost(trimmed) {
			*errs = append(*errs, fmt.Errorf("redis: addr %q must not target loopback/localhost outside dev", addr))
		}
	}
}

func (c Config) appendTopologyErrors(errs *[]error) {
	if len(c.Addrs) == 0 {
		*errs = append(*errs, errors.New("redis: addrs must contain at least one address"))
	}
	for _, addr := range c.Addrs {
		if strings.TrimSpace(addr) == "" {
			*errs = append(*errs, errors.New("redis: addrs must not contain empty address"))
			break
		}
	}
	if c.DB < 0 {
		*errs = append(*errs, errors.New("redis: db must be >= 0"))
	}
	if len(c.Addrs) > 1 && strings.TrimSpace(c.MasterName) == "" && c.DB != 0 {
		*errs = append(*errs, errors.New("redis: db must be 0 when running in cluster mode"))
	}
	if !c.TLSEnabled && strings.TrimSpace(c.TLSServerName) != "" {
		*errs = append(*errs, errors.New("redis: tls_server_name requires tls_enabled=true"))
	}
}

func (c Config) appendPoolAndTimeoutErrors(errs *[]error) {
	if c.PoolSize < 1 {
		*errs = append(*errs, errors.New("redis: pool_size must be >= 1"))
	}
	if c.MinIdleConns < 0 || c.MinIdleConns > c.PoolSize {
		*errs = append(*errs, errors.New("redis: min_idle_conns must be between 0 and pool_size"))
	}
	if c.PoolTimeout <= 0 {
		*errs = append(*errs, errors.New("redis: pool_timeout must be positive"))
	}
	if c.ConnMaxIdleTime <= 0 {
		*errs = append(*errs, errors.New("redis: conn_max_idle_time must be positive"))
	}
	if c.ConnMaxLifetime <= 0 {
		*errs = append(*errs, errors.New("redis: conn_max_lifetime must be positive"))
	}
	if c.DialTimeout <= 0 {
		*errs = append(*errs, errors.New("redis: dial_timeout must be positive"))
	}
	if c.ReadTimeout <= 0 {
		*errs = append(*errs, errors.New("redis: read_timeout must be positive"))
	}
	if c.WriteTimeout <= 0 {
		*errs = append(*errs, errors.New("redis: write_timeout must be positive"))
	}
	if c.MaxRetries < 0 {
		*errs = append(*errs, errors.New("redis: max_retries must be >= 0"))
	}
}

// Raw returns the underlying goredis.UniversalClient for domain-specific pipelines, streams, and pub/sub.
func (c *Client) Raw() goredis.UniversalClient {
	return c.raw
}

// Logger returns the configured logger, or nil when unset.
func (c *Client) Logger() *slog.Logger {
	if c == nil {
		return nil
	}
	return c.logger
}

// Key prefixes k with the configured deployment namespace.
func (c *Client) Key(k string) string {
	return c.prefix + k
}

// Ping verifies Redis connectivity for /readyz checks.
func (c *Client) Ping(ctx context.Context) error {
	return c.raw.Ping(ctx).Err()
}

// Publish broadcasts payload on a Redis Pub/Sub topic automatically namespaced by KeyPrefix.
func (c *Client) Publish(ctx context.Context, topic string, payload any) error {
	if c == nil || c.raw == nil {
		return errors.New("redis: client is nil")
	}
	return c.raw.Publish(ctx, c.pubSubTopic(topic), payload).Err()
}

// SubscribeLoop subscribes to topic (automatically namespaced by KeyPrefix) and invokes onMessage
// for each received payload until ctx is canceled. When the underlying Pub/Sub stream reconnects
// after an error, onReconnect is invoked so callers can resynchronize state.
func (c *Client) SubscribeLoop(
	ctx context.Context,
	topic string,
	onMessage func(context.Context, string),
	onReconnect func(context.Context),
) error {
	if c == nil || c.raw == nil {
		return errors.New("redis: client is nil")
	}
	prefixedTopic := c.pubSubTopic(topic)
	backoff := subscribeInitialBackoff
	reconnecting := false

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ps := c.raw.Subscribe(ctx, prefixedTopic)
		if _, err := ps.Receive(ctx); err != nil {
			_ = ps.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			reconnecting = true
			if waitErr := waitBackoff(ctx, backoff); waitErr != nil {
				return waitErr
			}
			backoff = min(backoff*2, subscribeMaxBackoff)
			continue
		}
		backoff = subscribeInitialBackoff
		if reconnecting && onReconnect != nil {
			onReconnect(ctx)
		}

		reconnecting = c.consumePubSub(ctx, ps, onMessage)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// Close closes the underlying Redis connection pool and unregisters OTel metric callbacks.
func (c *Client) Close() error {
	if c == nil || c.raw == nil {
		return nil
	}
	if c.metricsDone != nil {
		c.metricsOnce.Do(func() { close(c.metricsDone) })
	}
	return c.raw.Close()
}

func (c *Client) pubSubTopic(topic string) string {
	if c.prefix == "" || strings.HasPrefix(topic, c.prefix) {
		return topic
	}
	return c.Key(topic)
}

func (c *Client) consumePubSub(ctx context.Context, ps *goredis.PubSub, onMessage func(context.Context, string)) bool {
	stopClose := context.AfterFunc(ctx, func() {
		_ = ps.Close()
	})
	defer stopClose()

	for {
		msg, err := ps.ReceiveMessage(ctx)
		if err != nil {
			_ = ps.Close()
			return true
		}
		if msg != nil && onMessage != nil {
			onMessage(ctx, msg.Payload)
		}
	}
}

func waitBackoff(ctx context.Context, backoff time.Duration) error {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
