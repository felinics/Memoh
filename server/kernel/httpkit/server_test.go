package httpkit_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestNewHTTPServerWiringAndMaxBodyBytes(t *testing.T) {
	t.Parallel()

	srvCfg := httpkit.DefaultServerConfig("127.0.0.1:0")
	srvCfg.MaxBodyBytes = 8
	srvCfg.MaxHeaderCount = 42
	srvCfg.DrainDelay = 5 * time.Millisecond
	srvCfg.ShutdownTimeout = time.Second
	if err := srvCfg.Validate(); err != nil {
		t.Fatalf("srvCfg.Validate() failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			httpkit.WriteError(r.Context(), w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	srv := httpkit.NewHTTPServer(srvCfg, mux, true)
	if srv.MaxHeaderValueCount != 42 {
		t.Fatalf("MaxHeaderValueCount = %d, want 42", srv.MaxHeaderValueCount)
	}
	if srv.Protocols == nil || !srv.Protocols.UnencryptedHTTP2() {
		t.Fatal("expected H2C enabled on server Protocols")
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/upload", strings.NewReader("0123456789abcdef"))
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 from MaxBytesHandler + WriteError, got %d", rec.Code)
	}

	badEdge := httpkit.EdgeConfig{TrustedOrigins: []string{"*"}}
	if err := badEdge.Validate(); err == nil {
		t.Fatal("expected wildcard origin '*' to fail EdgeConfig.Validate")
	}
}

func TestRunServersEmitsLifecycleStructuredLogs(t *testing.T) {
	t.Parallel()

	srvCfg := httpkit.DefaultServerConfig("127.0.0.1:0")
	srvCfg.DrainDelay = time.Millisecond
	srvCfg.ShutdownTimeout = time.Second

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)

	ctx, cancel := context.WithCancel(t.Context())
	var drained bool
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpkit.RunServers(ctx, logger, func() { drained = true }, httpkit.ManagedServer{
			Name:   "public",
			Config: srvCfg,
			Server: httpkit.NewHTTPServer(srvCfg, http.NewServeMux(), false),
		})
	}()

	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("RunServers returned error: %v", err)
	}
	if !drained {
		t.Fatal("expected onDrain callback to be invoked")
	}

	dec := jsontext.NewDecoder(strings.NewReader(logBuf.String()))
	var msgs []string
	for {
		var rec struct {
			Msg string `json:"msg"`
		}
		if err := json.UnmarshalDecode(dec, &rec); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode lifecycle log: %v", err)
		}
		msgs = append(msgs, rec.Msg)
	}
	for _, want := range []string{"http_server_listening", "http_server_draining", "http_server_stopped"} {
		if !slices.Contains(msgs, want) {
			t.Fatalf("expected lifecycle log %q in %v (raw: %s)", want, msgs, logBuf.String())
		}
	}
}

func TestRunServersWithPreShutdownKeepsProbesAliveWhileDraining(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	rt := httpkit.NewRouter()
	rt.RegisterProbes()

	srvCfg := httpkit.DefaultServerConfig(addr)
	srvCfg.DrainDelay = 5 * time.Millisecond
	srvCfg.ShutdownTimeout = time.Second

	ctx, cancel := context.WithCancel(t.Context())
	preEntered := make(chan struct{})
	releasePre := make(chan struct{})
	var onDrainOrder, preOrder atomic.Int32
	var seq atomic.Int32

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpkit.RunServersWithPreShutdown(
			ctx,
			slog.New(slog.DiscardHandler),
			func() {
				rt.SetDraining(true)
				onDrainOrder.Store(seq.Add(1))
			},
			func() {
				preOrder.Store(seq.Add(1))
				close(preEntered)
				<-releasePre
			},
			httpkit.ManagedServer{
				Name:   "probe",
				Config: srvCfg,
				Server: httpkit.NewHTTPServer(srvCfg, rt, false),
			},
		)
	}()

	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	waitForHTTPStatus(t, client, "http://"+addr+"/healthz", http.StatusOK)

	cancel()
	<-preEntered

	// While beforeShutdown is running, /healthz must remain 200 and /readyz must return 503.
	checkHTTPStatus(t, client, "http://"+addr+"/healthz", http.StatusOK)
	checkHTTPStatus(t, client, "http://"+addr+"/readyz", http.StatusServiceUnavailable)

	close(releasePre)
	if runErr := <-errCh; runErr != nil {
		t.Fatalf("RunServersWithPreShutdown returned error: %v", runErr)
	}
	if onDrainOrder.Load() != 1 || preOrder.Load() != 2 {
		t.Fatalf("hook order = (onDrain=%d, beforeShutdown=%d), want (1, 2)", onDrainOrder.Load(), preOrder.Load())
	}
}

func TestRunServersForceClosesStalledConnectionAfterShutdownTimeout(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hang", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(inHandler)
		select {
		case <-r.Context().Done():
		case <-releaseHandler:
		}
	})

	srvCfg := httpkit.DefaultServerConfig(addr)
	srvCfg.DrainDelay = 0
	srvCfg.ShutdownTimeout = 40 * time.Millisecond

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpkit.RunServers(ctx, logger, nil, httpkit.ManagedServer{
			Name:   "stalled",
			Config: srvCfg,
			Server: httpkit.NewHTTPServer(srvCfg, mux, false),
		})
	}()

	reqDone := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 2 * time.Second}
		for range 50 {
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/hang", nil)
			if reqErr != nil {
				reqDone <- reqErr
				return
			}
			resp, doErr := client.Do(req)
			if doErr != nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			_, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			reqDone <- readErr
			return
		}
		reqDone <- errors.New("server never started")
	}()

	<-inHandler
	cancel()

	runErr := <-errCh
	close(releaseHandler)
	if runErr == nil || !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("RunServers error = %v, want context.DeadlineExceeded", runErr)
	}
	if !strings.Contains(logBuf.String(), `"msg":"http_server_force_closed"`) {
		t.Fatalf("expected http_server_force_closed log, got: %s", logBuf.String())
	}

	// Client stream should terminate promptly once Server.Close() force-closes the stalled socket.
	select {
	case reqErr := <-reqDone:
		if reqErr == nil {
			t.Log("client stream ended cleanly on forced close")
		}
	case <-time.After(time.Second):
		t.Fatal("stalled client request did not unblock after Server.Close()")
	}
}

func waitForHTTPStatus(t *testing.T, client *http.Client, url string, want int) {
	t.Helper()
	for range 100 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == want {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to return %d", url, want)
}

func checkHTTPStatus(t *testing.T, client *http.Client, url string, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("GET %s status = %d, want %d", url, resp.StatusCode, want)
	}
}
