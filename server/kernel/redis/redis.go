// Package redis provides a thin, instrumented Redis/Valkey rueidis client factory with key-prefix helpers.
package redis

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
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
	// ModeStandalone connects to a single Redis/Valkey node or transparent proxy without CLUSTER SLOTS discovery.
	ModeStandalone Mode = "standalone"
	// ModeSentinel discovers and follows the primary node via Redis Sentinel endpoints.
	ModeSentinel Mode = "sentinel"
	// ModeCluster discovers cluster slots and follows MOVED/ASK redirects, including single configuration endpoints.
	ModeCluster Mode = "cluster"

	defaultRedisAddr        = "127.0.0.1:6379"
	defaultDialTimeout      = 3 * time.Second
	defaultIOTimeout        = 5 * time.Second
	defaultPingInterval     = 3 * time.Second
	defaultMaxRetries       = 2
	readRetryInitialBackoff = 10 * time.Millisecond
	readRetryMaxBackoff     = 200 * time.Millisecond
	subscribeInitialBackoff = 100 * time.Millisecond
	subscribeMaxBackoff     = 5 * time.Second
	subscribeRetryResetGap  = 2 * subscribeMaxBackoff
	subscribeWarnInterval   = time.Minute
	sentinelTopologyRefresh = 5 * time.Second
	maxRetryShift           = 6
	retryStatePruneLimit    = 64
)

var (
	// ErrClientNotConfigured indicates a Redis operation was attempted on a nil or uninitialized Client.
	ErrClientNotConfigured = errors.New("redis: client is nil")
	// ErrClientClosed indicates a Redis operation was attempted after Client.Close was called.
	ErrClientClosed = errors.New("redis: client is closed")

	knownRedisErrorCategories = map[string]string{
		"NOPERM":      "redis_noperm",
		"NOAUTH":      "redis_noauth",
		"WRONGPASS":   "redis_wrongpass",
		"READONLY":    "redis_readonly",
		"CLUSTERDOWN": "redis_clusterdown",
		"LOADING":     "redis_loading",
		"NOSCRIPT":    "redis_noscript",
		"OOM":         "redis_oom",
		"BUSY":        "redis_busy",
		"CROSSSLOT":   "redis_crossslot",
		"MOVED":       "redis_moved",
		"ASK":         "redis_ask",
		"TRYAGAIN":    "redis_tryagain",
		"ERR":         "redis_err",
	}
)

// Mode selects the Redis/Valkey deployment topology.
type Mode string

// Config configures Redis/Valkey standalone, Sentinel failover, or Cluster connectivity backed by rueidis.
type Config struct {
	// Mode explicitly selects the topology ("standalone", "sentinel", or "cluster"; empty defaults to "standalone").
	Mode Mode `json:"mode,omitzero" schema:"enum=standalone|sentinel|cluster" doc:"Redis topology mode: standalone (default), sentinel, or cluster"`
	// Addrs lists one or more Redis, Sentinel, or Cluster host:port seed/configuration endpoints.
	Addrs []string `json:"addrs" doc:"One or more Redis/Sentinel/Cluster host:port endpoints (single configuration/discovery endpoint supported in cluster mode)"`
	// MasterName selects the Redis Sentinel master set name (required when mode="sentinel"; forbidden otherwise).
	MasterName string `json:"master_name,omitzero" doc:"Redis Sentinel master set name (required when mode=sentinel)"`
	// SentinelUsername supplies the optional Redis Sentinel ACL username (only valid when mode="sentinel").
	SentinelUsername string `json:"sentinel_username,omitzero" doc:"Optional Redis Sentinel ACL username (only valid when mode=sentinel)"`
	// SentinelPassword supplies the optional Redis Sentinel authentication secret (only valid when mode="sentinel").
	SentinelPassword config.Secret `json:"sentinel_password,omitzero" doc:"Optional Redis Sentinel authentication password (only valid when mode=sentinel; prefer env or _FILE secret injection)"`
	// Username supplies the Redis ACL username when authentication is enabled.
	Username string `json:"username,omitzero" doc:"Optional Redis ACL username"`
	// Password supplies the Redis authentication secret.
	Password config.Secret `json:"password,omitzero" doc:"Optional Redis authentication password (prefer MEMOH_REDIS__PASSWORD or _FILE secret injection)"`
	// DB selects the logical Redis database index (must be 0 in cluster mode).
	DB int `json:"db,omitzero" doc:"Logical Redis database index (must be 0 in cluster mode; default 0)"`
	// KeyPrefix namespaces keys created via Client.Key. Cluster prefixes must leave hash tags to the keys.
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
	// IOTimeout maps to rueidis ConnWriteTimeout, bounding socket write deadlines and idle PING reply
	// timeouts (defaults to 5s when zero). Once rueidis enters pipelined multiplexing mode, per-command
	// timeouts are governed by the caller's context, while PingInterval and IOTimeout bound silent
	// dead-connection teardown to at most 2*PingInterval + IOTimeout.
	IOTimeout time.Duration `json:"io_timeout,omitzero" doc:"Socket write deadline and idle PING reply timeout via rueidis ConnWriteTimeout (0 uses default 5s; in pipelined mode per-command timeouts come from caller ctx and silent dead-connection teardown is bounded by 2*ping_interval+io_timeout)"`
	// PingInterval maps to net.Dialer.KeepAlive, setting the TCP keepalive and idle PING probe
	// interval on the shared connection (defaults to 3s when zero). Combined with IOTimeout,
	// silent dead-connection teardown in pipelined mode is bounded by at most 2*PingInterval + IOTimeout.
	PingInterval time.Duration `json:"ping_interval,omitzero" doc:"TCP keepalive and idle PING probe interval via net.Dialer.KeepAlive (0 uses default 3s; combined with io_timeout, bounds silent dead-connection teardown to 2*ping_interval+io_timeout)"`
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

type pubSubRetryState struct {
	lastAt        time.Time
	attemptOffset int
}

// Client wraps a lazily initialized, OTel-instrumented rueidis.Client with explicit namespace prefixing,
// shared single-connection Pub/Sub multiplexing, and readiness checks.
type Client struct {
	configured    bool
	cfg           Config
	tlsCfg        *tls.Config
	dialer        func(ctx context.Context, network, addr string) (net.Conn, error)
	now           func() time.Time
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
		Mode:         ModeStandalone,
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
		now:           time.Now,
		prefix:        cfg.KeyPrefix,
		meterProvider: cfg.MeterProvider,
		logger:        cfg.Logger,
		closeCtx:      closeCtx,
		closeCancel:   closeCancel,
	}
	client.pubsub = newPubSubBus(client)
	return client, nil
}

// ErrorCategory returns a low-cardinality, sanitized classification string for a Redis operation error
// suitable for structured warning logs without exposing command payloads or credentials.
func ErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	if cat := classifySentinelError(err); cat != "" {
		return cat
	}
	if re, ok := errors.AsType[*rueidis.RedisError](err); ok {
		return classifyRedisProtocolError(re)
	}
	if _, ok := errors.AsType[net.Error](err); ok || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "network"
	}
	return "internal"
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
	if !c.TLSEnabled && strings.TrimSpace(c.TLSServerName) != "" {
		*errs = append(*errs, errors.New("redis: tls_server_name requires tls_enabled=true"))
	}
	c.appendModeErrors(errs)
}

func (c Config) appendModeErrors(errs *[]error) {
	hasMasterName := strings.TrimSpace(c.MasterName) != ""
	hasSentinelAuth := strings.TrimSpace(c.SentinelUsername) != "" || !c.SentinelPassword.IsEmpty()
	switch c.resolvedMode() {
	case ModeStandalone:
		if len(c.Addrs) > 1 {
			*errs = append(*errs, errors.New("redis: standalone mode requires a single address (set mode=cluster or mode=sentinel for multiple addrs)"))
		}
		if hasMasterName {
			*errs = append(*errs, errors.New("redis: master_name requires mode=sentinel"))
		}
		if hasSentinelAuth {
			*errs = append(*errs, errors.New("redis: sentinel_username and sentinel_password require mode=sentinel"))
		}
	case ModeCluster:
		if strings.ContainsAny(c.KeyPrefix, "{}") {
			*errs = append(*errs, errors.New("redis: key_prefix must not contain '{' or '}' in cluster mode"))
		}
		if hasMasterName {
			*errs = append(*errs, errors.New("redis: master_name is forbidden in cluster mode"))
		}
		if hasSentinelAuth {
			*errs = append(*errs, errors.New("redis: sentinel_username and sentinel_password are forbidden in cluster mode"))
		}
		if c.DB != 0 {
			*errs = append(*errs, errors.New("redis: db must be 0 when running in cluster mode"))
		}
	case ModeSentinel:
		if !hasMasterName {
			*errs = append(*errs, errors.New("redis: master_name is required when mode=sentinel"))
		}
	default:
		*errs = append(*errs, fmt.Errorf("redis: mode %q must be one of %q, %q, or %q", c.Mode, ModeStandalone, ModeSentinel, ModeCluster))
	}
}

func (c Config) resolvedMode() Mode {
	if c.Mode == "" {
		return ModeStandalone
	}
	return c.Mode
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
func (c *Client) Publish(ctx context.Context, channel, payload string) error {
	if !isValidChannel(channel) {
		return ErrInvalidChannel
	}
	rc, err := c.Raw(ctx)
	if err != nil {
		return err
	}
	return rc.Do(ctx, rc.B().Publish().Channel(c.pubSubChannel(channel)).Message(payload).Build()).Error()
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
	// Leave PipelineMultiplex at 0 (rueidis default: up to 4 multiplexed pipes per node) so
	// concurrent commands spread across TCP connections while noreply SUBSCRIBE stays pinned to pipe 0.
	opt := rueidis.ClientOption{
		InitAddress:      slices.Clone(c.cfg.Addrs),
		Username:         c.cfg.Username,
		Password:         c.cfg.Password.ExposeSecret(),
		SelectDB:         c.cfg.DB,
		TLSConfig:        c.tlsCfg,
		Dialer:           dialer,
		ConnWriteTimeout: ioTimeout,
		ClientSetInfo:    rueidis.DisableClientSetInfo,
		DisableCache:     true,
		RetryDelay:       c.retryDelayFunc(),
		DialCtxFn:        c.dialWithClose,
	}
	switch c.cfg.resolvedMode() {
	case ModeSentinel:
		opt.Sentinel = rueidis.SentinelOption{
			MasterSet:               strings.TrimSpace(c.cfg.MasterName),
			Username:                c.cfg.SentinelUsername,
			Password:                c.cfg.SentinelPassword.ExposeSecret(),
			TLSConfig:               c.tlsCfg,
			Dialer:                  dialer,
			TopologyRefreshInterval: sentinelTopologyRefresh,
		}
	case ModeCluster:
		// Leave ForceSingleClient=false and Sentinel zero so rueidis discovers cluster slots
		// and follows MOVED/ASK redirects even with a single configuration/discovery endpoint.
	default:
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
	var (
		mu     sync.Mutex
		states = make(map[string]pubSubRetryState)
	)
	return func(attempts int, cmd rueidis.Completed, err error) time.Duration {
		if cmd.NoReply() {
			effectiveAttempt := c.nextPubSubRetryAttempt(&mu, states, cmd, attempts)
			delay := jitteredBackoff(effectiveAttempt, subscribeInitialBackoff, subscribeMaxBackoff)
			if c.logger != nil {
				errMsg := ""
				if err != nil {
					errMsg = err.Error()
				}
				c.logger.Warn(
					"redis_pubsub_connection_failed",
					slog.Int("attempt", effectiveAttempt),
					slog.Duration("retry_delay", delay),
					slog.String("error", errMsg),
				)
			}
			return delay
		}
		if attempts > c.cfg.MaxRetries {
			return -1
		}
		return jitteredBackoff(max(attempts, 1), readRetryInitialBackoff, readRetryMaxBackoff)
	}
}

func (c *Client) nextPubSubRetryAttempt(
	mu *sync.Mutex,
	states map[string]pubSubRetryState,
	cmd rueidis.Completed,
	attempts int,
) int {
	key := strings.Join(cmd.Commands(), "\x00")
	now := c.currentTime()
	mu.Lock()
	defer mu.Unlock()

	st, ok := states[key]
	if !ok || attempts <= st.attemptOffset || now.Sub(st.lastAt) > subscribeRetryResetGap {
		st.attemptOffset = max(attempts-1, 0)
	}
	effectiveAttempt := max(attempts-st.attemptOffset, 1)
	st.lastAt = now
	if len(states) >= retryStatePruneLimit {
		for k, existing := range states {
			if now.Sub(existing.lastAt) > subscribeRetryResetGap {
				delete(states, k)
			}
		}
	}
	states[key] = st
	return effectiveAttempt
}

func (c *Client) currentTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) withCloseCancel(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(c.closeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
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

func isValidChannel(channel string) bool {
	return channel != "" && strings.TrimSpace(channel) == channel
}

func jitteredBackoff(attempt int, initial, maximum time.Duration) time.Duration {
	if initial <= 0 {
		return 0
	}
	if maximum > 0 && initial > maximum {
		initial = maximum
	}
	shift := min(max(attempt-1, 0), maxRetryShift)
	capDelay := initial << shift
	if maximum > 0 && (capDelay <= 0 || capDelay > maximum) {
		capDelay = maximum
	}
	half := capDelay / 2
	if half <= 0 {
		return capDelay
	}
	return half + randomDuration(capDelay-half)
}

func randomDuration(limit time.Duration) time.Duration {
	if limit <= 0 {
		return 0
	}
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(limit)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

func classifySentinelError(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	case errors.Is(err, ErrClientNotConfigured):
		return "client_not_configured"
	case errors.Is(err, ErrClientClosed):
		return "client_closed"
	case errors.Is(err, ErrPubSubBusClosed):
		return "pubsub_bus_closed"
	case errors.Is(err, ErrSubscriptionClosed):
		return "subscription_closed"
	case errors.Is(err, ErrInvalidChannel):
		return "invalid_channel"
	default:
		return ""
	}
}

func classifyRedisProtocolError(re *rueidis.RedisError) string {
	if re == nil || re.IsNil() {
		return "redis_nil"
	}
	code, _, _ := strings.Cut(strings.TrimSpace(re.Error()), " ")
	if cat, ok := knownRedisErrorCategories[strings.ToUpper(code)]; ok {
		return cat
	}
	return "redis_protocol_error"
}
