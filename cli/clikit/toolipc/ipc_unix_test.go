//go:build linux || darwin

package toolipc

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServeReturnsGrantOrDenied(t *testing.T) {
	t.Parallel()
	want := validTestGrant()
	var calls atomic.Int32
	socket, stop, err := Serve(t.Context(), func(ctx context.Context) (Grant, error) {
		if PeerPID(ctx) != os.Getpid() {
			t.Error("handler did not observe connecting PeerPID")
		}
		switch calls.Add(1) {
		case 1:
			return want, nil
		case 2:
			return Grant{}, ErrDenied
		default:
			return want, errors.New("internal failure")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	got, err := Fetch(t.Context(), socket)
	if err != nil || got != want {
		t.Fatalf("call 1: got (%+v, %v), want (%+v, nil)", got, err, want)
	}
	got, err = Fetch(t.Context(), socket)
	if !errors.Is(err, ErrDenied) || got != (Grant{}) {
		t.Fatalf("call 2: got (%+v, %v), want empty and ErrDenied", got, err)
	}
	got, err = Fetch(t.Context(), socket)
	if !errors.Is(err, ErrUnavailable) || got != (Grant{}) {
		t.Fatalf("call 3: got (%+v, %v), want empty and ErrUnavailable", got, err)
	}
}

func TestReadReplyRejectsUnsafeFrames(t *testing.T) {
	t.Parallel()
	good := validTestGrant()
	rawGood, err := json.Marshal(wireReply{
		BaseURL:     good.BaseURL,
		Credential:  good.Credential,
		ExecutionID: good.ExecutionID,
		WorkspaceID: good.WorkspaceID,
		TenantID:    good.TenantID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, readErr := readReply(t.Context(), bytes.NewReader(rawGood)); readErr != nil || got != good {
		t.Fatalf("valid frame rejected: (%+v, %v)", got, readErr)
	}
	if got, readErr := readReply(t.Context(), strings.NewReader(`{"denied":true}`)); !errors.Is(readErr, ErrDenied) || got != (Grant{}) {
		t.Fatalf("denied frame: (%+v, %v)", got, readErr)
	}
	for _, body := range []string{
		``,
		`{}`,
		`{"denied":false}`,
		`{"denied":true,"base_url":"https://api.memoh.example"}`,
		`{"base_url":"https://api.memoh.example","credential":"` + good.Credential + `","execution_id":"exec_1","workspace_id":"wrk_1","tenant_id":"tnt_1","extra":1}`,
		`{"base_url":"http://api.memoh.example","credential":"` + good.Credential + `","execution_id":"exec_1","workspace_id":"wrk_1","tenant_id":"tnt_1"}`,
		`{"denied":true,"denied":true}`,
		`{"denied":true} `,
		string(rawGood) + string(rawGood),
	} {
		if got, readErr := readReply(t.Context(), strings.NewReader(body)); !errors.Is(readErr, ErrUnavailable) || got != (Grant{}) {
			t.Errorf("unsafe frame %q accepted as (%+v, %v)", body, got, readErr)
		}
	}
}

func TestServeRejectsNonEmptyRequests(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	socket, stop, err := Serve(t.Context(), func(context.Context) (Grant, error) {
		calls.Add(1)
		return validTestGrant(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, payload := range []string{
		"",
		"other\n",
		"{}\n",
		"{}{}",
		`{"args":["list"]}`,
		`{"execution_id":"exec_forged"}`,
	} {
		var dialer net.Dialer
		conn, dialErr := dialer.DialContext(t.Context(), "unix", socket)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		unix, ok := conn.(*net.UnixConn)
		if !ok {
			t.Fatal("expected a Unix socket")
		}
		if _, writeErr := io.WriteString(unix, payload); writeErr != nil {
			t.Fatal(writeErr)
		}
		if closeErr := unix.CloseWrite(); closeErr != nil {
			t.Fatal(closeErr)
		}
		reply, readErr := io.ReadAll(unix)
		_ = unix.Close()
		if len(reply) != 0 || calls.Load() != 0 || readErr != nil {
			t.Fatalf("invalid payload %q: %d reply bytes, %d calls, %v", payload, len(reply), calls.Load(), readErr)
		}
	}
}

func TestServeLifetimeAndClientCap(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if PeerPID(ctx) != 0 {
		t.Fatal("a plain context has no peer")
	}
	started := make(chan context.Context, maxClients+1)
	socket, stop, err := Serve(ctx, func(call context.Context) (Grant, error) {
		started <- call
		<-call.Done()
		return validTestGrant(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := filepath.Dir(socket)
	for path, mode := range map[string]fs.FileMode{dir: fs.ModeDir | 0o700, socket: fs.ModeSocket | 0o600} {
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode().Type()|info.Mode().Perm() != mode {
			t.Fatalf("expected %v, got %v (%v)", mode, info, statErr)
		}
	}
	results := make(chan error, maxClients)
	for range maxClients {
		go func() {
			_, callErr := Fetch(ctx, socket)
			results <- callErr
		}()
	}
	var calls []context.Context
	for range maxClients {
		select {
		case call := <-started:
			if PeerPID(call) != os.Getpid() {
				t.Fatal("handler did not identify the connecting process")
			}
			if _, ok := call.Deadline(); !ok {
				t.Fatal("call without deadline")
			}
			calls = append(calls, call)
		case <-ctx.Done():
			t.Fatal("concurrent clients did not reach the handler")
		}
	}
	if _, err := Fetch(ctx, socket); err == nil || len(started) != 0 || calls[0].Err() != nil {
		t.Fatal("excess request was not rejected immediately")
	}
	stop()
	for _, call := range calls {
		if !errors.Is(call.Err(), context.Canceled) || <-results == nil {
			t.Fatal("closing the socket did not invalidate active requests")
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("socket directory survived shutdown")
	}
	if _, err := Fetch(ctx, socket); err == nil || strings.Contains(err.Error(), socket) {
		t.Fatal("closed socket still works or its path leaked")
	}
}
