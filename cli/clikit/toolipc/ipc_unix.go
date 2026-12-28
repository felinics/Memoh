//go:build linux || darwin

package toolipc

import (
	"bytes"
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const (
	maxFrame   = 4 << 10
	maxClients = 8
)

var emptyRequest = []byte("{}")

type wireReply struct {
	BaseURL     string `json:"base_url,omitzero"`
	Credential  string `json:"credential,omitzero"`
	ExecutionID string `json:"execution_id,omitzero"`
	WorkspaceID string `json:"workspace_id,omitzero"`
	TenantID    string `json:"tenant_id,omitzero"`
	Denied      bool   `json:"denied,omitzero"`
}

func (r wireReply) toGrant() (Grant, error) {
	if r.Denied {
		if r.BaseURL != "" || r.Credential != "" || r.ExecutionID != "" || r.WorkspaceID != "" || r.TenantID != "" {
			return Grant{}, ErrUnavailable
		}
		return Grant{}, ErrDenied
	}
	g := Grant{
		BaseURL:     r.BaseURL,
		Credential:  r.Credential,
		ExecutionID: r.ExecutionID,
		WorkspaceID: r.WorkspaceID,
		TenantID:    r.TenantID,
	}
	if !g.Valid() {
		return Grant{}, ErrUnavailable
	}
	return g, nil
}

// Serve creates a private socket for one terminal execution. The handler must
// check the peer on every call: filesystem permissions do not isolate the same
// UID. Cancel ctx or call the returned function to stop serving and remove the
// socket.
func Serve(ctx context.Context, call Handler) (string, func(), error) {
	if ctx.Err() != nil || call == nil {
		return "", nil, ErrUnavailable
	}
	dir := dirPrefix + rand.Text()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", nil, ErrUnavailable
	}
	socket := filepath.Join(dir, socketName)
	var cfg net.ListenConfig
	listener, err := cfg.Listen(ctx, "unix", socket)
	if err != nil {
		_ = os.Remove(dir)
		return "", nil, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(ctx)
	closeFunc := sync.OnceFunc(func() {
		cancel()
		_ = listener.Close() // Also unlinks the socket.
		_ = os.Remove(dir)
	})
	if err := os.Chmod(socket, 0o600); err != nil {
		closeFunc()
		return "", nil, ErrUnavailable
	}
	context.AfterFunc(ctx, closeFunc)
	go func() {
		defer closeFunc()
		accept(ctx, listener, call)
	}()
	return socket, closeFunc, nil
}

func accept(ctx context.Context, listener net.Listener, call Handler) {
	slots := make(chan struct{}, maxClients)
	for ctx.Err() == nil {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				answer(ctx, conn, call)
			}()
		default:
			_ = conn.Close()
		}
	}
}

func answer(ctx context.Context, conn net.Conn, call Handler) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	defer closeOnCancel(ctx, conn)()

	pid := peerPID(conn)
	if pid <= 0 {
		return
	}
	if !readEmptyRequest(conn) || ctx.Err() != nil {
		return
	}
	grant, err := call(context.WithValue(ctx, peerKey{}, pid))
	if ctx.Err() != nil {
		return
	}
	var out wireReply
	switch {
	case errors.Is(err, ErrDenied):
		out = wireReply{Denied: true}
	case err == nil && grant.Valid():
		out = wireReply{
			BaseURL:     grant.BaseURL,
			Credential:  grant.Credential,
			ExecutionID: grant.ExecutionID,
			WorkspaceID: grant.WorkspaceID,
			TenantID:    grant.TenantID,
		}
	default:
		return
	}
	reply, marshalErr := json.Marshal(out)
	if marshalErr == nil && len(reply) <= maxFrame && ctx.Err() == nil {
		_, _ = conn.Write(reply)
	}
}

func peerPID(conn net.Conn) int {
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return 0
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	if err := raw.Control(func(fd uintptr) { pid = socketPID(int(fd)) }); err != nil {
		return 0
	}
	return pid
}

func exchange(ctx context.Context, socket string) (Grant, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return Grant{}, ErrUnavailable
	}
	defer closeOnCancel(ctx, conn)()
	unix, ok := conn.(*net.UnixConn)
	if !ok || peerPID(conn) <= 0 {
		return Grant{}, ErrUnavailable
	}
	if _, err := unix.Write(emptyRequest); err != nil || unix.CloseWrite() != nil {
		return Grant{}, ErrUnavailable
	}
	return readReply(ctx, unix)
}

func readEmptyRequest(r io.Reader) bool {
	raw, err := io.ReadAll(io.LimitReader(r, maxFrame+1))
	return err == nil && bytes.Equal(raw, emptyRequest)
}

func readReply(ctx context.Context, r io.Reader) (Grant, error) {
	var reply wireReply
	if !readFrame(r, &reply) || ctx.Err() != nil {
		return Grant{}, ErrUnavailable
	}
	return reply.toGrant()
}

// Require EOF and an exact round trip so missing, null, or duplicate fields
// cannot slip past decoding.
func readFrame(r io.Reader, dst any) bool {
	raw, err := io.ReadAll(io.LimitReader(r, maxFrame+1))
	if err != nil || len(raw) == 0 || len(raw) > maxFrame || json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	frame, err := json.Marshal(dst)
	return err == nil && bytes.Equal(raw, frame)
}

func closeOnCancel(ctx context.Context, conn net.Conn) func() {
	closeConn := func() { _ = conn.Close() }
	stop := context.AfterFunc(ctx, closeConn)
	return func() {
		stop()
		closeConn()
	}
}
