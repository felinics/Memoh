package httpkit

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	defaultPprofAddr            = "127.0.0.1:6060"
	pprofManagedServerName      = "diagnostics_pprof_http"
	defaultPprofWriteTimeout    = 120 * time.Second
	defaultPprofShutdownTimeout = 5 * time.Second
	pprofPortBase               = 10
	pprofPortBitSize            = 16
)

// DiagnosticsConfig configures optional, fail-closed runtime diagnostics listeners.
type DiagnosticsConfig struct {
	// PprofEnabled enables the dedicated loopback-only net/http/pprof diagnostics listener.
	PprofEnabled bool `json:"pprof_enabled,omitzero" doc:"Enable dedicated loopback-only net/http/pprof diagnostics listener (default false)"`
	// PprofAddr configures the TCP listen address for the dedicated pprof diagnostics server.
	PprofAddr string `json:"pprof_addr,omitzero" doc:"Listen address for dedicated pprof diagnostics server (default 127.0.0.1:6060; must be loopback in non-dev)"`
}

// DefaultDiagnosticsConfig returns fail-closed runtime diagnostics defaults with pprof disabled.
func DefaultDiagnosticsConfig() DiagnosticsConfig {
	return DiagnosticsConfig{
		PprofEnabled: false,
		PprofAddr:    defaultPprofAddr,
	}
}

// NewPprofHandler constructs an isolated http.Handler serving net/http/pprof endpoints
// on a dedicated http.ServeMux rather than http.DefaultServeMux.
func NewPprofHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	return mux
}

// NewPprofManagedServer constructs a dedicated ManagedServer for net/http/pprof diagnostics when cfg.PprofEnabled is true.
// When disabled, it returns a zero ManagedServer and false.
func NewPprofManagedServer(cfg DiagnosticsConfig) (ManagedServer, bool) {
	if !cfg.PprofEnabled {
		return ManagedServer{}, false
	}

	srvCfg := DefaultServerConfig(cfg.resolvedPprofAddr())
	srvCfg.WriteTimeout = defaultPprofWriteTimeout
	srvCfg.DrainDelay = 0
	srvCfg.ShutdownTimeout = defaultPprofShutdownTimeout

	return ManagedServer{
		Name:   pprofManagedServerName,
		Config: srvCfg,
		Server: NewHTTPServer(srvCfg, NewPprofHandler(), false),
	}, true
}

// Validate checks pprof listener address syntax when PprofEnabled is true.
func (c DiagnosticsConfig) Validate() error {
	if !c.PprofEnabled {
		return nil
	}
	_, err := parsePprofHost(c.resolvedPprofAddr())
	return err
}

// ValidateEnv enforces fail-closed environment-aware diagnostics invariants.
// When PprofEnabled is false, ValidateEnv returns nil.
// Outside development (!isDev), PprofAddr must explicitly bind to a loopback host.
func (c DiagnosticsConfig) ValidateEnv(isDev bool) error {
	if !c.PprofEnabled {
		return nil
	}
	addr := c.resolvedPprofAddr()
	host, err := parsePprofHost(addr)
	if err != nil {
		return err
	}
	if !isDev && !httpclient.IsLoopbackHost(host) {
		return fmt.Errorf("httpkit: pprof_addr %q must bind explicitly to a loopback host outside dev", addr)
	}
	return nil
}

func (c DiagnosticsConfig) resolvedPprofAddr() string {
	if trimmed := strings.TrimSpace(c.PprofAddr); trimmed != "" {
		return trimmed
	}
	return defaultPprofAddr
}

func parsePprofHost(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("httpkit: invalid pprof_addr %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("httpkit: invalid pprof_addr %q: %w", addr, errors.New("port is required"))
	}
	if _, err := strconv.ParseUint(port, pprofPortBase, pprofPortBitSize); err != nil {
		return "", fmt.Errorf("httpkit: invalid pprof_addr %q port %q: %w", addr, port, err)
	}
	return host, nil
}
