package httpkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultServerReadHeaderTimeout = 5 * time.Second
	defaultServerReadTimeout       = 30 * time.Second
	defaultServerIdleTimeout       = 120 * time.Second
	defaultServerMaxHeaderBytes    = 65536
	defaultServerMaxHeaderCount    = 100
	defaultServerMaxBodyBytes      = 4194304
	defaultServerDrainDelay        = 3 * time.Second
	defaultServerShutdownTimeout   = 20 * time.Second
	minServerMaxHeaderBytes        = 1024
)

// ServerConfig defines timeout, header/body limit, and graceful drain settings for an HTTP listener.
type ServerConfig struct {
	// Addr is the TCP listen address (for example ":18080").
	Addr string `json:"addr"`
	// ReadHeaderTimeout bounds reading HTTP request headers.
	ReadHeaderTimeout time.Duration `json:"read_header_timeout"`
	// ReadTimeout bounds reading the entire HTTP request including body.
	ReadTimeout time.Duration `json:"read_timeout"`
	// WriteTimeout bounds response writing (0 preserves SSE/streaming endpoints).
	WriteTimeout time.Duration `json:"write_timeout,omitzero"`
	// IdleTimeout bounds idle HTTP keep-alive connections.
	IdleTimeout time.Duration `json:"idle_timeout"`
	// MaxHeaderBytes limits total HTTP request header size in bytes.
	MaxHeaderBytes int `json:"max_header_bytes"`
	// MaxHeaderCount limits the number of HTTP header lines/values accepted.
	MaxHeaderCount int `json:"max_header_count"`
	// MaxBodyBytes caps HTTP request bodies via MaxBytesHandler when positive.
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// DrainDelay waits after signaling unready before calling Server.Shutdown.
	DrainDelay time.Duration `json:"drain_delay"`
	// ShutdownTimeout bounds graceful HTTP server shutdown.
	ShutdownTimeout time.Duration `json:"shutdown_timeout"`
	// GRPCReflectionEnabled enables gRPC Server Reflection v1/v1alpha for ConnectRPC services on this listener.
	GRPCReflectionEnabled bool `json:"grpc_reflection_enabled,omitzero" doc:"Enable gRPC Server Reflection v1/v1alpha for ConnectRPC services on this listener (default false; forbidden on public plane in non-dev)"`
}

// ManagedServer pairs a named *http.Server with its ServerConfig for coordinated graceful shutdown.
type ManagedServer struct {
	// Name identifies the HTTP listener in startup logs and shutdown errors.
	Name string
	// Config holds the listener timeouts and drain configuration.
	Config ServerConfig
	// Server is the configured *http.Server instance to run and shut down.
	Server *http.Server
	// Listener optionally provides a pre-bound net.Listener; when non-nil, Server.Serve is used instead of ListenAndServe.
	Listener net.Listener
}

// DefaultServerConfig returns production-hardened HTTP listener defaults with WriteTimeout=0 for SSE/streaming safety.
func DefaultServerConfig(addr string) ServerConfig {
	return ServerConfig{
		Addr:              addr,
		ReadHeaderTimeout: defaultServerReadHeaderTimeout,
		ReadTimeout:       defaultServerReadTimeout,
		WriteTimeout:      0,
		IdleTimeout:       defaultServerIdleTimeout,
		MaxHeaderBytes:    defaultServerMaxHeaderBytes,
		MaxHeaderCount:    defaultServerMaxHeaderCount,
		MaxBodyBytes:      defaultServerMaxBodyBytes,
		DrainDelay:        defaultServerDrainDelay,
		ShutdownTimeout:   defaultServerShutdownTimeout,
	}
}

// NewHTTPServer constructs a *http.Server with all ServerConfig bounds, MaxHeaderValueCount, MaxBytesHandler, and optional H2C wired.
func NewHTTPServer(cfg ServerConfig, handler http.Handler, enableH2C bool) *http.Server {
	wrapped := handler
	if wrapped == nil {
		wrapped = http.NotFoundHandler()
	}
	if cfg.MaxBodyBytes > 0 {
		wrapped = http.MaxBytesHandler(wrapped, cfg.MaxBodyBytes)
	}
	srv := &http.Server{
		Addr:                cfg.Addr,
		Handler:             wrapped,
		ReadHeaderTimeout:   cfg.ReadHeaderTimeout,
		ReadTimeout:         cfg.ReadTimeout,
		WriteTimeout:        cfg.WriteTimeout,
		IdleTimeout:         cfg.IdleTimeout,
		MaxHeaderBytes:      cfg.MaxHeaderBytes,
		MaxHeaderValueCount: cfg.MaxHeaderCount,
	}
	if enableH2C || cfg.GRPCReflectionEnabled {
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		protocols.SetUnencryptedHTTP2(true)
		srv.Protocols = &protocols
	}
	return srv
}

// RunServers starts all ManagedServers, waits for ctx cancellation or listener failure, invokes onDrain,
// honors DrainDelay for load-balancer endpoint propagation, and shuts down each server within ShutdownTimeout.
func RunServers(
	ctx context.Context,
	logger *slog.Logger,
	onDrain func(),
	servers ...ManagedServer,
) error {
	return RunServersWithPreShutdown(ctx, logger, onDrain, nil, servers...)
}

// RunServersWithPreShutdown behaves like RunServers, additionally running beforeShutdown after DrainDelay
// and before calling Server.Shutdown on each managed server. This allows callers such as worker processes
// to drain background workloads while keeping liveness/readiness probes responsive (with /readyz returning 503).
func RunServersWithPreShutdown(
	ctx context.Context,
	logger *slog.Logger,
	onDrain func(),
	beforeShutdown func(),
	servers ...ManagedServer,
) error {
	return runServersWithPreShutdown(ctx, logger, onDrain, beforeShutdown, servers...)
}

func runServersWithPreShutdown(
	ctx context.Context,
	logger *slog.Logger,
	onDrain func(),
	beforeShutdown func(),
	servers ...ManagedServer,
) error {
	errCh := startManagedServers(ctx, logger, servers)

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		runErr = err
	}

	if onDrain != nil {
		onDrain()
	}

	waitForDrainDelay(ctx, logger, runErr, servers)

	if beforeShutdown != nil {
		beforeShutdown()
	}

	return shutdownManagedServers(ctx, logger, runErr, servers)
}

func startManagedServers(ctx context.Context, logger *slog.Logger, servers []ManagedServer) <-chan error {
	errCh := make(chan error, len(servers))
	for _, entry := range servers {
		addr := entry.Server.Addr
		if entry.Listener != nil {
			addr = entry.Listener.Addr().String()
		}
		if logger != nil {
			logger.InfoContext(ctx, "http_server_listening",
				slog.String("server", entry.Name),
				slog.String("addr", addr),
			)
		}
		go func(m ManagedServer, listenAddr string) {
			var err error
			if m.Listener != nil {
				err = m.Server.Serve(m.Listener)
			} else {
				err = m.Server.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s (%s): %w", m.Name, listenAddr, err)
			}
		}(entry, addr)
	}
	return errCh
}

func waitForDrainDelay(ctx context.Context, logger *slog.Logger, runErr error, servers []ManagedServer) {
	var maxDrainDelay time.Duration
	if runErr == nil {
		for _, entry := range servers {
			if entry.Config.DrainDelay > maxDrainDelay {
				maxDrainDelay = entry.Config.DrainDelay
			}
		}
	}
	logCtx := context.WithoutCancel(ctx)
	if logger != nil {
		if runErr != nil {
			logger.WarnContext(logCtx, "http_server_draining",
				slog.Int("server_count", len(servers)),
				slog.Int64("drain_delay_ms", maxDrainDelay.Milliseconds()),
				slog.String("error", runErr.Error()),
			)
		} else {
			logger.InfoContext(logCtx, "http_server_draining",
				slog.Int("server_count", len(servers)),
				slog.Int64("drain_delay_ms", maxDrainDelay.Milliseconds()),
			)
		}
	}
	if maxDrainDelay > 0 {
		timer := time.NewTimer(maxDrainDelay)
		<-timer.C
	}
}

func shutdownManagedServers(ctx context.Context, logger *slog.Logger, runErr error, servers []ManagedServer) error {
	var (
		mu           sync.Mutex
		shutdownErrs []error
		wg           sync.WaitGroup
	)
	if runErr != nil {
		shutdownErrs = append(shutdownErrs, runErr)
	}

	logCtx := context.WithoutCancel(ctx)
	for _, entry := range servers {
		wg.Go(func() {
			timeout := entry.Config.ShutdownTimeout
			if timeout <= 0 {
				timeout = DefaultServerConfig(entry.Server.Addr).ShutdownTimeout
			}
			sCtx, cancel := context.WithTimeout(logCtx, timeout)
			defer cancel()
			if err := entry.Server.Shutdown(sCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				// Force-close lingering connections (e.g. stalled streaming/SSE handlers) so they do not
				// keep executing against DB/Redis pools that are about to be closed after RunServers returns.
				_ = entry.Server.Close()
				if logger != nil {
					logger.WarnContext(logCtx, "http_server_force_closed",
						slog.String("server", entry.Name),
						slog.String("error", err.Error()),
					)
				}
				mu.Lock()
				shutdownErrs = append(shutdownErrs, fmt.Errorf("shutdown %s: %w", entry.Name, err))
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	joined := errors.Join(shutdownErrs...)
	if logger != nil {
		if joined != nil {
			logger.ErrorContext(logCtx, "http_server_stopped",
				slog.Int("server_count", len(servers)),
				slog.String("error", joined.Error()),
			)
		} else {
			logger.InfoContext(logCtx, "http_server_stopped",
				slog.Int("server_count", len(servers)),
			)
		}
	}
	return joined
}

// Validate enforces listener address, timeout, header/body cap, and drain bounds.
func (c ServerConfig) Validate() error {
	var errs []error
	if strings.TrimSpace(c.Addr) == "" {
		errs = append(errs, errors.New("httpkit: addr is required"))
	}
	if c.ReadHeaderTimeout <= 0 {
		errs = append(errs, errors.New("httpkit: read_header_timeout must be positive"))
	}
	if c.ReadTimeout <= 0 {
		errs = append(errs, errors.New("httpkit: read_timeout must be positive"))
	} else if c.ReadHeaderTimeout > c.ReadTimeout {
		errs = append(errs, errors.New("httpkit: read_header_timeout must not exceed read_timeout"))
	}
	if c.WriteTimeout < 0 {
		errs = append(errs, errors.New("httpkit: write_timeout must not be negative"))
	}
	if c.IdleTimeout <= 0 {
		errs = append(errs, errors.New("httpkit: idle_timeout must be positive"))
	}
	if c.MaxHeaderBytes < minServerMaxHeaderBytes {
		errs = append(errs, errors.New("httpkit: max_header_bytes must be >= 1024"))
	}
	if c.MaxHeaderCount < 1 {
		errs = append(errs, errors.New("httpkit: max_header_count must be >= 1"))
	}
	if c.MaxBodyBytes < 0 {
		errs = append(errs, errors.New("httpkit: max_body_bytes must not be negative"))
	}
	if c.DrainDelay < 0 {
		errs = append(errs, errors.New("httpkit: drain_delay must not be negative"))
	}
	if c.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("httpkit: shutdown_timeout must be positive"))
	}
	return errors.Join(errs...)
}
