// Package toolipc delivers a terminal's restricted tool credential and trusted
// server target over a private local socket bound to the calling process.
package toolipc

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// SocketEnv names the socket inherited by the command and its children.
	SocketEnv = "MEMOHD_TOOL_SOCKET"
	// ExecutionIDEnv names the execution associated with the terminal.
	// It carries no authority.
	ExecutionIDEnv = "MEMOHD_EXECUTION_ID"
	// AskCapabilityHeader is set to "1" by clients that support top-level ask
	// commands. It conveys neither identity nor permission.
	AskCapabilityHeader = "X-Memoh-Ask-Cli"
	// AgentCapabilityHeader advertises managed command discovery, not permission.
	AgentCapabilityHeader = "X-Memoh-Agent-Cli"
	// CommandOutcomeUnknown marks an unconfirmed command result on the wire.
	CommandOutcomeUnknown = "Command outcome unknown.\n"
	// AskOutcomeUnknown marks an unconfirmed question creation on the wire.
	AskOutcomeUnknown = "Ask outcome unknown.\n"
	// ProviderModelRequired marks a probe missing a default or explicit model.
	ProviderModelRequired = "Provider has no default model; pass --model <MODEL>.\n"
	// SessionHasSchedules marks an archive refused until the session's schedules are deleted.
	SessionHasSchedules = "Session has schedules; delete them before archiving.\n"
	// CredentialPrefix prefixes raw URL-safe base64 tool credentials.
	CredentialPrefix = "wt_"
	// CredentialSize is the raw byte length of a restricted tool credential.
	CredentialSize = 32
	// Timeout bounds one local IPC exchange and tool RPC call.
	Timeout = 5 * time.Second
	// MCPTimeout bounds an MCP discovery, reconnect, or on-demand tool call RPC.
	MCPTimeout = 75 * time.Second
	// AskWaitTimeout bounds a blocking ask wait RPC call.
	AskWaitTimeout = 30 * time.Minute
	// MaxArgs limits the argument count passed after tool.
	MaxArgs = 64
	// MaxArgBytes limits the combined length of arguments passed after tool.
	MaxArgBytes = 16 << 10
	// MaxStream limits tool stdin, stdout, and stderr payloads.
	MaxStream = 64 << 10
)

const (
	// Keep the socket address short even when TMPDIR is a long per-user path.
	dirPrefix  = "/tmp/memoh-tool-"
	socketName = "cli"
)

// ErrUnavailable reports a missing, busy, or timed-out IPC endpoint, not a
// revoked delegation.
var ErrUnavailable = errors.New("memoh tool: call unavailable")

// ErrDenied reports that the caller is not authorized to use this terminal's
// tool credential.
var ErrDenied = errors.New("memoh tool: access denied")

// Grant carries the trusted server origin, restricted bearer credential, and
// public scope identifiers for one active terminal.
type Grant struct {
	// BaseURL is the trusted server origin (https://, or http:// on loopback).
	BaseURL string `json:"base_url,omitzero"`
	// Credential is the opaque bearer token formatted as wt_<rawURLBase64>.
	Credential string `json:"credential,omitzero"`
	// ExecutionID is the public execution TypeID bound to the terminal.
	ExecutionID string `json:"execution_id,omitzero"`
	// WorkspaceID is the public workspace TypeID bound to the terminal.
	WorkspaceID string `json:"workspace_id,omitzero"`
	// TenantID is the public tenant TypeID bound to the terminal.
	TenantID string `json:"tenant_id,omitzero"`
}

// Handler resolves the tool grant for the process identified by PeerPID.
// Return ErrDenied when the peer or terminal is no longer authorized.
type Handler func(context.Context) (Grant, error)

type peerKey struct{}

// Valid reports whether g carries a safe server origin, a well-formed tool
// credential, and non-empty scope identifiers without control characters.
func (g Grant) Valid() bool {
	return ValidBaseURL(g.BaseURL) &&
		ValidEncodedCredential(g.Credential) &&
		validID(g.ExecutionID) &&
		validID(g.WorkspaceID) &&
		validID(g.TenantID)
}

// ManagedRoots lists root names that may reach the restricted CLI. It does
// not authorize operations. The signed launcher must not link the parser.
func ManagedRoots() []string {
	return []string{"tool", "ask", "session", "agent", "provider", "acp", "event", "schedule", "mcp"}
}

// ReservedEnv reports whether a script would override daemon settings or
// personal login controls. An explicit server or tenant is not a credential.
func ReservedEnv(name string) bool {
	key := strings.ToUpper(name)
	switch key {
	case "MEMOH_TOKEN", "MEMOH_CONFIG", "MEMOH_PROFILE", "MEMOH_NO_PROFILE":
		return true
	default:
		return strings.HasPrefix(key, "MEMOHD_")
	}
}

// ValidSocketPath reports whether path matches the private tool socket layout.
func ValidSocketPath(path string) bool {
	ok, err := filepath.Match(dirPrefix+"*/"+socketName, path)
	return err == nil && ok
}

// ValidBaseURL reports whether raw is an HTTPS or HTTP origin
// with no credentials, path, query, or fragment.
func ValidBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || strings.ContainsAny(raw, "?#'\"\\ \t\r\n") {
		return false
	}
	if addr, addrErr := netip.ParseAddr(u.Hostname()); addrErr == nil && addr.Unmap().IsUnspecified() {
		return false
	}
	return true
}

// ValidCredential reports whether raw is a non-zero 32-byte tool credential.
func ValidCredential(raw []byte) bool {
	var zero [CredentialSize]byte
	return len(raw) == CredentialSize && subtle.ConstantTimeCompare(raw, zero[:]) != 1
}

// EncodeCredential formats raw as wt_<rawURLBase64>.
func EncodeCredential(raw []byte) (string, bool) {
	if !ValidCredential(raw) {
		return "", false
	}
	return CredentialPrefix + base64.RawURLEncoding.EncodeToString(raw), true
}

// ValidEncodedCredential reports whether s is a canonical wt_<rawURLBase64>
// encoding of a non-zero 32-byte tool credential.
func ValidEncodedCredential(s string) bool {
	encoded, ok := strings.CutPrefix(s, CredentialPrefix)
	if !ok || len(encoded) != base64.RawURLEncoding.EncodedLen(CredentialSize) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	return err == nil && ValidCredential(raw) && base64.RawURLEncoding.EncodeToString(raw) == encoded
}

// ValidArgs checks the argument count, total byte length, UTF-8 validity, and
// absence of NUL bytes.
func ValidArgs(args []string) bool {
	if len(args) > MaxArgs {
		return false
	}
	remaining := MaxArgBytes
	for _, arg := range args {
		if len(arg) > remaining || !utf8.ValidString(arg) || strings.IndexByte(arg, 0) >= 0 {
			return false
		}
		remaining -= len(arg)
	}
	return true
}

// PeerPID returns the kernel-reported process ID of the connecting client
// during a call, or zero when no trusted peer is available.
func PeerPID(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	pid, _ := ctx.Value(peerKey{}).(int)
	return pid
}

// Fetch requests the tool grant for the calling process from socket.
func Fetch(ctx context.Context, socket string) (Grant, error) {
	if !ValidSocketPath(socket) || ctx.Err() != nil {
		return Grant{}, ErrUnavailable
	}
	return exchange(ctx, socket)
}

// ReadInput reads at most MaxStream bytes from stdin while respecting ctx.
// A pipe writer may keep stdin open indefinitely; the caller does not take
// ownership of stdin.
func ReadInput(ctx context.Context, stdin io.Reader) ([]byte, bool) {
	if stdin == nil {
		return nil, false
	}
	input := make(chan []byte, 1)
	go func() {
		defer close(input)
		data, err := io.ReadAll(io.LimitReader(stdin, MaxStream+1))
		if err == nil && len(data) <= MaxStream {
			input <- data
		}
	}()
	select {
	case <-ctx.Done():
		return nil, false
	case data, ok := <-input:
		return data, ok
	}
}

// WriteStream writes all of data to w when non-empty.
func WriteStream(w io.Writer, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	n, err := w.Write(data)
	return err == nil && n == len(data)
}

func validID(id string) bool {
	if id == "" || len(id) > 128 || !utf8.ValidString(id) {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}
