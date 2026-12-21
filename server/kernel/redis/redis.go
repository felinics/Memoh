// Package redis provides a thin, instrumented Redis/Valkey rueidis client factory with key-prefix helpers.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/rueidis"
	"github.com/redis/rueidis/rueidisotel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	defaultRedisAddr        = "127.0.0.1:6379"
	defaultDialTimeout      = 3 * time.Second
	defaultIOTimeout        = 5 * time.Second
	defaultPingInterval     = 30 * time.Second
	defaultMaxRetries       = 2
	subscribeInitialBackoff = 100 * time.Millisecond
	subscribeMaxBackoff     = 5 * time.Second
	sentinelTopologyRefresh = 5 * time.Second
	maxRetryShift           = 6
)

var (
	// ErrClientNotConfigured indicates a Redis operation was attempted on a nil or uninitialized Client.
	ErrClientNotConfigured = errors.New("redis: client is nil")
	// ErrClientClosed indicates a Redis operation was attempted after Client.Close was called.
	ErrClientClosed = errors.New("redis: client is closed")
)

// Config configures Redis/Valkey single-node, Sentinel failover, or Cluster connectivity backed by rueidis.
type Config struct {
	// Addrs lists one or more Redis/Sentinel/Cluster host:port endpoints.
	Addrs []string `json:"addrs" doc:"One or more Redis/Sentinel/Cluster host:port endpoints (single addr uses standalone mode; multiple addrs without master_name use cluster mode)"`
	// MasterName selects Redis Sentinel failover mode when non-empty.
	MasterName string `json:"master_name,omitzero" doc:"Redis Sentinel master set name; when non-empty, addrs are treated as Sentinel endpoints"`
	// Username supplies the Redis ACL username when authentication is enabled.
	Username string `json:"username,omitzero" doc:"Optional Redis ACL username"`
	// Password supplies the Redis authentication secret.
	Password config.Secret `json:"password,omitzero" doc:"Optional Redis authentication password (prefer MEMOH_REDIS__PASSWORD or _FILE secret injection)"`
	// DB selects the logical Redis database index (must be 0 in cluster mode).
	DB int `json:"db,omitzero" doc:"Logical Redis database index (must be 0 in cluster mode; default 0)"`
	// KeyPrefix namespaces keys created via Client.Key.
	KeyPrefix string `json:"key_prefix" doc:"Namespace prefix prepended to keys and Pub/Sub channels (default \"memoh:\")"`
	// TLSEnabled enables TLS transport encryption to Redis nodes.
	TLSEnabled bool `json:"tls_enabled,omitzero" doc:"Enable TLS transport encryption (required outside dev when strict TLS is active)"`
	// TLSServerName overrides the TLS SNI hostname when TLSEnabled is true.
	TLSServerName string `json:"tls_server_name,omitzero" doc:"Optional TLS SNI hostname override (requires tls_enabled=true)"`
	// TLSAllowTLS12 relaxes minimum TLS protocol version from TLS 1.3 to TLS 1.2 for legacy Redis endpoints.
	TLSAllowTLS12 bool `json:"tls_allow_tls12,omitzero" doc:"Allow TLS 1.2 minimum instead of TLS 1.3 for legacy Redis endpoints (default false)"`
	// TLSConfig optionally supplies a base TLS configuration (for example custom RootCAs or client certificates)
	// overlaid with kernel/crypto.ApplyInternalTLS when TLSEnabled is true or TLSConfig is non-nil.
	TLSConfig *tls.Config `json:"-"`
	// DialTimeout bounds TCP/TLS connection establishment to Redis.
	DialTimeout time.Duration `json:"dial_timeout" doc:"TCP/TLS dial timeout; must be positive (default 3s)"`
	// IOTimeout maps to rueidis ConnWriteTimeout, bounding connection read/write deadlines and
	// periodic PING reply timeouts across all commands (defaults to 5s when zero).
	IOTimeout time.Duration `json:"io_timeout,omitzero" doc:"Connection read/write deadline and periodic PING reply timeout via rueidis ConnWriteTimeout (0 uses default 5s)"`
	// PingInterval maps to net.Dialer.KeepAlive, setting the TCP keepalive and idle PING probe
	// interval on the shared connection (defaults to 30s when zero).
	PingInterval time.Duration `json:"ping_interval,omitzero" doc:"TCP keepalive and idle PING probe interval via net.Dialer.KeepAlive (0 uses default 30s)"`
	// MaxRetries sets the retry count for retryable Redis commands on transient network errors.
	MaxRetries int `json:"max_retries" doc:"Maximum retries for retryable Redis commands on transient errors; must be >= 0 (default 2)"`
	// MeterProvider optionally overrides the OTel MeterProvider used for Redis and rate-limit metrics.
	MeterProvider metric.MeterProvider `json:"-"`
	// TracerProvider optionally overrides the OTel TracerProvider used for Redis spans.
	TracerProvider trace.TracerProvider `json:"-"`
	// Logger optionally receives structured warning events for rate-limiter fallbacks and connection issues.
	Logger *slog.Logger `json:"-"`
}

type clientDialAttempt struct {
	done chan struct{}
	err  error
}

// Client wraps a lazily initialized, OTel-instrumented rueidis.Client with explicit namespace prefixing,
// shared single-connection Pub/Sub multiplexing, and readiness checks.
type Client struct {
	configured    bool
	cfg           Config
	tlsCfg        *tls.Config
	dialer        func(ctx context.Context, network, addr string) (net.Conn, error)
	prefix        string
	meterProvider metric.MeterProvider
	logger        *slog.Logger
	pubsub        *PubSubBus

	mu          sync.Mutex
	rc          rueidis.Client
	dialAttempt *clientDialAttempt
	closed      bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
	closeOnce   sync.Once
	wg          sync.WaitGroup
}

// DefaultConfig returns production-safe Redis/Valkey defaults for the single-connection multiplexed rueidis client.
func DefaultConfig() Config {
	return Config{
		Addrs:        []string{defaultRedisAddr},
		DialTimeout:  defaultDialTimeout,
		IOTimeout:    defaultIOTimeout,
		PingInterval: defaultPingInterval,
		MaxRetries:   defaultMaxRetries,
	}
}

// Open validates cfg and constructs a lazily connecting Redis/Valkey Client backed by rueidis
// with OpenTelemetry tracing and metrics wired (raw DB statements disabled to prevent token/OTP leakage).
func Open(cfg Config) (*Client, error) {
	return openWithDialer(cfg, nil)
}

func openWithDialer(
	cfg Config,
	dialer func(ctx context.Context, network, addr string) (net.Conn, error),
) (*Client, error) {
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

	closeCtx, closeCancel := context.WithCancel(context.Background())
	client := &Client{
		configured:    true,
		cfg:           cfg,
		tlsCfg:        tlsCfg,
		dialer:        dialer,
		prefix:        cfg.KeyPrefix,
		meterProvider: cfg.MeterProvider,
		logger:        cfg.Logger,
		closeCtx:      closeCtx,
		closeCancel:   closeCancel,
	}
	client.pubsub = newPubSubBus(client)
	return client, nil
}

// Enabled reports whether at least one Redis/Valkey endpoint address is configured.
func (c Config) Enabled() bool {
	return len(c.Addrs) > 0
}

// Validate enforces Redis topology, TLS, and transport invariants.
func (c Config) Validate() error {
	var errs []error
	c.appendTopologyErrors(&errs)
	c.appendTransportErrors(&errs)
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

func (c Config) appendTransportErrors(errs *[]error) {
	if c.DialTimeout <= 0 {
		*errs = append(*errs, errors.New("redis: dial_timeout must be positive"))
	}
	if c.IOTimeout < 0 {
		*errs = append(*errs, errors.New("redis: io_timeout must be >= 0"))
	}
	if c.PingInterval < 0 {
		*errs = append(*errs, errors.New("redis: ping_interval must be >= 0"))
	}
	if c.MaxRetries < 0 {
		*errs = append(*errs, errors.New("redis: max_retries must be >= 0"))
	}
}

// Enabled reports whether this Client was initialized by Open without triggering any network I/O.
func (c *Client) Enabled() bool {
	return c != nil && c.configured
}

// Raw lazily initializes and returns the underlying OTel-instrumented rueidis.Client directly.
func (c *Client) Raw(ctx context.Context) (rueidis.Client, error) {
	if !c.Enabled() {
		return nil, ErrClientNotConfigured
	}
	return c.ensureClient(ctx)
}

// Logger returns the configured logger, or nil when unset.
func (c *Client) Logger() *slog.Logger {
	if c == nil {
		return nil
	}
	return c.logger
}

// Key prefixes k with the configured deployment namespace (returns k unchanged when c is nil).
func (c *Client) Key(k string) string {
	if c == nil {
		return k
	}
	return c.prefix + k
}

// Ping verifies Redis connectivity for /readyz checks.
func (c *Client) Ping(ctx context.Context) error {
	rc, err := c.Raw(ctx)
	if err != nil {
		return err
	}
	return rc.Do(ctx, rc.B().Ping().Build()).Error()
}

// Publish broadcasts payload on a Redis Pub/Sub channel automatically namespaced by KeyPrefix.
func (c *Client) Publish(ctx context.Context, channel string, payload any) error {
	if !isValidChannel(channel) {
		return ErrInvalidChannel
	}
	rc, err := c.Raw(ctx)
	if err != nil {
		return err
	}
	var msg string
	switch v := payload.(type) {
	case string:
		msg = v
	case []byte:
		msg = string(v)
	default:
		msg = fmt.Sprint(v)
	}
	return rc.Do(ctx, rc.B().Publish().Channel(c.pubSubChannel(channel)).Message(msg).Build()).Error()
}

// PubSub returns the Client's shared multiplexed Pub/Sub bus.
// The bus shares the underlying rueidis connection across channels and is closed solely by Client.Close.
// Returns nil when the Client is nil or uninitialized.
func (c *Client) PubSub() *PubSubBus {
	if !c.Enabled() {
		return nil
	}
	return c.pubsub
}

// Close idempotently shuts down the shared Pub/Sub bus and underlying rueidis client.
func (c *Client) Close() error {
	if !c.Enabled() {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.pubsub != nil {
			c.pubsub.beginClose()
		}
		c.mu.Lock()
		c.closed = true
		rc := c.rc
		c.rc = nil
		c.mu.Unlock()

		c.closeCancel()
		if rc != nil {
			rc.Close()
		}
		c.wg.Wait()
		if c.pubsub != nil {
			c.pubsub.waitClosed()
		}
	})
	return nil
}

func (c *Client) pubSubChannel(channel string) string {
	if c.prefix == "" || strings.HasPrefix(channel, c.prefix) {
		return channel
	}
	return c.Key(channel)
}

func (c *Client) ensureClient(ctx context.Context) (rueidis.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrClientClosed
		}
		if c.rc != nil {
			rc := c.rc
			c.mu.Unlock()
			return rc, nil
		}
		attempt := c.dialAttempt
		if attempt == nil {
			attempt = &clientDialAttempt{done: make(chan struct{})}
			c.dialAttempt = attempt
			c.wg.Add(1)
			go c.runClientDial(attempt)
		}
		c.mu.Unlock()

		select {
		case <-attempt.done:
			if attempt.err != nil {
				return nil, attempt.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.closeCtx.Done():
			return nil, ErrClientClosed
		}
	}
}

func (c *Client) runClientDial(attempt *clientDialAttempt) {
	defer c.wg.Done()
	rc, err := c.newRueidisClient()

	var closeAfterUnlock bool
	c.mu.Lock()
	if c.dialAttempt == attempt {
		c.dialAttempt = nil
	}
	switch {
	case err != nil:
		attempt.err = err
	case c.closed:
		attempt.err = ErrClientClosed
		closeAfterUnlock = true
	default:
		c.rc = rc
	}
	c.mu.Unlock()

	if closeAfterUnlock {
		rc.Close()
	}
	close(attempt.done)
}

func (c *Client) buildRueidisOption() rueidis.ClientOption {
	pingInterval := c.cfg.PingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	ioTimeout := c.cfg.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = defaultIOTimeout
	}
	dialer := net.Dialer{Timeout: c.cfg.DialTimeout, KeepAlive: pingInterval}
	// ConnLifetime is intentionally omitted so rueidis never emits errConnExpired and replays
	// non-idempotent commands (INCR, PUBLISH, Lua scripts) across connection rotation.
	opt := rueidis.ClientOption{
		InitAddress:       slices.Clone(c.cfg.Addrs),
		Username:          c.cfg.Username,
		Password:          c.cfg.Password.ExposeSecret(),
		SelectDB:          c.cfg.DB,
		TLSConfig:         c.tlsCfg,
		Dialer:            dialer,
		ConnWriteTimeout:  ioTimeout,
		ClientSetInfo:     rueidis.DisableClientSetInfo,
		DisableCache:      true,
		PipelineMultiplex: -1,
		RetryDelay:        c.retryDelayFunc(),
		DialCtxFn:         c.dialWithClose,
	}
	switch {
	case strings.TrimSpace(c.cfg.MasterName) != "":
		opt.Sentinel = rueidis.SentinelOption{
			MasterSet:               c.cfg.MasterName,
			TLSConfig:               c.tlsCfg,
			Dialer:                  dialer,
			TopologyRefreshInterval: sentinelTopologyRefresh,
		}
	case len(c.cfg.Addrs) == 1:
		opt.ForceSingleClient = true
	}
	return opt
}

func (c *Client) newRueidisClient() (rueidis.Client, error) {
	opt := c.buildRueidisOption()

	var otelOpts []rueidisotel.Option
	if c.cfg.TracerProvider != nil {
		otelOpts = append(otelOpts, rueidisotel.WithTracerProvider(c.cfg.TracerProvider))
	}
	if c.cfg.MeterProvider != nil {
		otelOpts = append(otelOpts, rueidisotel.WithMeterProvider(c.cfg.MeterProvider))
	}
	rc, err := rueidisotel.NewClient(opt, otelOpts...)
	if err != nil {
		if rc != nil {
			rc.Close()
		}
		return nil, err
	}
	return rc, nil
}

func (c *Client) retryDelayFunc() rueidis.RetryDelayFn {
	return func(attempts int, cmd rueidis.Completed, err error) time.Duration {
		delay := min(subscribeMaxBackoff, subscribeInitialBackoff<<min(attempts-1, maxRetryShift))
		if cmd.NoReply() {
			if c.logger != nil {
				c.logger.Warn(
					"redis_pubsub_connection_failed",
					slog.Int("attempt", attempts),
					slog.Duration("retry_delay", delay),
					slog.String("error", err.Error()),
				)
			}
			return delay
		}
		if attempts > c.cfg.MaxRetries {
			return -1
		}
		return delay
	}
}

func (c *Client) withCloseCancel(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(c.closeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func isValidChannel(channel string) bool {
	return channel != "" && strings.TrimSpace(channel) == channel
}

func (c *Client) dialWithClose(
	ctx context.Context,
	addr string,
	d *net.Dialer,
	tlsCfg *tls.Config,
) (net.Conn, error) {
	dialCtx, cancel := c.withCloseCancel(ctx)
	defer cancel()
	if c.dialer != nil {
		return c.dialer(dialCtx, "tcp", addr)
	}
	if tlsCfg != nil {
		td := tls.Dialer{NetDialer: d, Config: tlsCfg}
		return td.DialContext(dialCtx, "tcp", addr)
	}
	return d.DialContext(dialCtx, "tcp", addr)
}
