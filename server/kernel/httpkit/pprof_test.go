package httpkit_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestDiagnosticsConfigDefaultsDisabled(t *testing.T) {
	t.Parallel()

	cfg := httpkit.DefaultDiagnosticsConfig()
	if cfg.PprofEnabled {
		t.Fatal("expected DefaultDiagnosticsConfig().PprofEnabled to be false")
	}
	if cfg.PprofAddr != "127.0.0.1:6060" {
		t.Fatalf("DefaultDiagnosticsConfig().PprofAddr = %q, want %q", cfg.PprofAddr, "127.0.0.1:6060")
	}
	if err := cfg.ValidateEnv(false); err != nil {
		t.Fatalf("DefaultDiagnosticsConfig().ValidateEnv(false) failed: %v", err)
	}
	if err := cfg.ValidateEnv(true); err != nil {
		t.Fatalf("DefaultDiagnosticsConfig().ValidateEnv(true) failed: %v", err)
	}

	ms, ok := httpkit.NewPprofManagedServer(cfg)
	if ok {
		t.Fatalf("expected NewPprofManagedServer to return false when disabled, got %+v", ms)
	}
	if ms.Server != nil || ms.Name != "" {
		t.Fatalf("expected zero ManagedServer when disabled, got %+v", ms)
	}
}

func TestDiagnosticsConfigValidateEnv(t *testing.T) {
	t.Parallel()

	t.Run("disabled_ignores_addr", func(t *testing.T) {
		t.Parallel()

		cfg := httpkit.DiagnosticsConfig{
			PprofEnabled: false,
			PprofAddr:    "0.0.0.0:6060",
		}
		if err := cfg.ValidateEnv(false); err != nil {
			t.Fatalf("disabled DiagnosticsConfig.ValidateEnv(false) returned error: %v", err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("disabled DiagnosticsConfig.Validate() returned error: %v", err)
		}
	})

	acceptNonDev := []string{
		"",
		"127.0.0.1:6060",
		"127.0.0.2:6060",
		"[::1]:6060",
		"localhost:6060",
		"LOCALHOST:6060",
		"127.0.0.1:0",
	}
	for _, addr := range acceptNonDev {
		t.Run("non_dev_accepts_"+addr, func(t *testing.T) {
			t.Parallel()

			cfg := httpkit.DiagnosticsConfig{
				PprofEnabled: true,
				PprofAddr:    addr,
			}
			if err := cfg.ValidateEnv(false); err != nil {
				t.Fatalf("ValidateEnv(false) rejected loopback addr %q: %v", addr, err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate() rejected valid addr %q: %v", addr, err)
			}
		})
	}

	rejectNonDev := []string{
		":6060",
		"0.0.0.0:6060",
		"[::]:6060",
		"10.0.0.5:6060",
		"diag.internal:6060",
		"not-an-addr",
		"127.0.0.1:",
		"127.0.0.1:abc",
		"127.0.0.1:70000",
	}
	for _, addr := range rejectNonDev {
		t.Run("non_dev_rejects_"+addr, func(t *testing.T) {
			t.Parallel()

			cfg := httpkit.DiagnosticsConfig{
				PprofEnabled: true,
				PprofAddr:    addr,
			}
			if err := cfg.ValidateEnv(false); err == nil {
				t.Fatalf("expected ValidateEnv(false) to reject addr %q", addr)
			}
		})
	}

	t.Run("dev_allows_wildcard_but_rejects_malformed", func(t *testing.T) {
		t.Parallel()

		for _, addr := range []string{":6060", "0.0.0.0:6060", "127.0.0.1:6060", "[::1]:6060", "localhost:6060"} {
			cfg := httpkit.DiagnosticsConfig{PprofEnabled: true, PprofAddr: addr}
			if err := cfg.ValidateEnv(true); err != nil {
				t.Fatalf("ValidateEnv(true) rejected addr %q: %v", addr, err)
			}
		}
		for _, addr := range []string{"not-an-addr", "127.0.0.1:", "127.0.0.1:abc", "127.0.0.1:70000"} {
			cfg := httpkit.DiagnosticsConfig{PprofEnabled: true, PprofAddr: addr}
			if err := cfg.ValidateEnv(true); err == nil {
				t.Fatalf("expected ValidateEnv(true) to reject malformed addr %q", addr)
			}
		}
	})
}

func TestNewPprofManagedServerEnabled(t *testing.T) {
	t.Parallel()

	cfg := httpkit.DiagnosticsConfig{
		PprofEnabled: true,
	}
	ms, ok := httpkit.NewPprofManagedServer(cfg)
	if !ok {
		t.Fatal("expected NewPprofManagedServer to return true when enabled")
	}
	if ms.Name != "diagnostics_pprof_http" {
		t.Fatalf("ManagedServer.Name = %q, want %q", ms.Name, "diagnostics_pprof_http")
	}
	if ms.Config.Addr != "127.0.0.1:6060" {
		t.Fatalf("ManagedServer.Config.Addr = %q, want %q", ms.Config.Addr, "127.0.0.1:6060")
	}
	if ms.Config.WriteTimeout < 60*time.Second {
		t.Fatalf("ManagedServer.Config.WriteTimeout = %v, want generous timeout >= 60s for CPU profiling", ms.Config.WriteTimeout)
	}
	if err := ms.Config.Validate(); err != nil {
		t.Fatalf("ManagedServer.Config.Validate() failed: %v", err)
	}
	if ms.Server == nil || ms.Server.Handler == nil {
		t.Fatal("expected non-nil *http.Server and Handler")
	}
	if ms.Server.Addr != "127.0.0.1:6060" {
		t.Fatalf("ManagedServer.Server.Addr = %q, want %q", ms.Server.Addr, "127.0.0.1:6060")
	}

	srv := httptest.NewTestServer(t, ms.Server.Handler)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/debug/pprof/", nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /debug/pprof/ via managed server handler failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/pprof/ status = %d, want 200", resp.StatusCode)
	}
}

func TestNewPprofHandlerIsolationAndEndpoints(t *testing.T) {
	// Not parallel because this test swaps http.DefaultServeMux to prove NewPprofHandler
	// registers zero routes on http.DefaultServeMux.
	origDefaultMux := http.DefaultServeMux
	isolatedDefaultMux := http.NewServeMux()
	http.DefaultServeMux = isolatedDefaultMux
	t.Cleanup(func() {
		http.DefaultServeMux = origDefaultMux
	})

	handler := httpkit.NewPprofHandler()
	srv := httptest.NewTestServer(t, handler)

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/symbol"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com"+path, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s body: %v", path, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body: %s)", path, resp.StatusCode, string(body))
		}
		if path == "/debug/pprof/" && !strings.Contains(string(body), "goroutine") {
			t.Fatalf("GET /debug/pprof/ body missing goroutine index entry")
		}
	}

	// Verify POST is rejected on GET-only pprof endpoints.
	postReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/debug/pprof/", nil)
	if err != nil {
		t.Fatalf("new POST request: %v", err)
	}
	postResp, err := srv.Client().Do(postReq)
	if err != nil {
		t.Fatalf("POST /debug/pprof/ failed: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /debug/pprof/ status = %d, want 405", postResp.StatusCode)
	}

	// Verify NewPprofHandler did not register anything onto http.DefaultServeMux.
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
		defaultReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		defaultRec := httptest.NewRecorder()
		isolatedDefaultMux.ServeHTTP(defaultRec, defaultReq)
		if defaultRec.Code != http.StatusNotFound {
			t.Fatalf("http.DefaultServeMux unexpectedly served %s with status %d, want 404", path, defaultRec.Code)
		}
	}

	// Verify standard httpkit.Router and nil-handler NewHTTPServer never expose pprof.
	rt := httpkit.NewRouter()
	rtReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
	rtRec := httptest.NewRecorder()
	rt.ServeHTTP(rtRec, rtReq)
	if rtRec.Code != http.StatusNotFound {
		t.Fatalf("httpkit.Router unexpectedly served /debug/pprof/ with status %d, want 404", rtRec.Code)
	}

	nilSrv := httpkit.NewHTTPServer(httpkit.DefaultServerConfig("127.0.0.1:0"), nil, false)
	nilRec := httptest.NewRecorder()
	nilSrv.Handler.ServeHTTP(nilRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil))
	if nilRec.Code != http.StatusNotFound {
		t.Fatalf("NewHTTPServer with nil handler unexpectedly served /debug/pprof/ with status %d, want 404", nilRec.Code)
	}
}

func TestServerConfigGRPCReflectionDefaultsDisabled(t *testing.T) {
	t.Parallel()

	cfg := httpkit.DefaultServerConfig(":18080")
	if cfg.GRPCReflectionEnabled {
		t.Fatal("expected DefaultServerConfig().GRPCReflectionEnabled to default to false")
	}
	plainSrv := httpkit.NewHTTPServer(cfg, httpkit.NewRouter(), false)
	if plainSrv.Protocols != nil && plainSrv.Protocols.UnencryptedHTTP2() {
		t.Fatal("expected unencrypted HTTP/2 to stay disabled when both enableH2C and GRPCReflectionEnabled are false")
	}

	cfg.GRPCReflectionEnabled = true
	reflSrv := httpkit.NewHTTPServer(cfg, httpkit.NewRouter(), false)
	if reflSrv.Protocols == nil || !reflSrv.Protocols.HTTP1() || !reflSrv.Protocols.UnencryptedHTTP2() {
		t.Fatal("expected HTTP/1.1 + unencrypted HTTP/2 (H2C) when GRPCReflectionEnabled is true")
	}
}
