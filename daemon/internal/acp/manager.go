// Package acp supervises external ACP agent subprocesses with piped stdio JSON-RPC framing.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	maxLineBytes       = 4 << 20
	maxStderrTailBytes = 16 << 10
	closeKillGrace     = 2 * time.Second
	maxCanceledBridges = 256
	canceledBridgeTTL  = 2 * time.Minute
)

// OpenSpec defines one external ACP subprocess launch (never interpreted through a shell).
type OpenSpec struct {
	Command        string
	Args           []string
	Dir            string
	Directories    []string
	BaseEnv        []string
	Env            []string
	ToolCredential []byte
	ExecutionID    string
	ServerURL      string
	Identity       upstream.Identity
}

// Observer receives asynchronous stdout lines and terminal process exit notifications.
type Observer struct {
	OnLine func(bridgeID, line string)
	OnExit func(bridgeID string, exitCode *int32, message string)
}

type managedBridge struct {
	id          string
	executionID string
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	tool        *toolBridge
	writeMu     sync.Mutex
	done        chan struct{}
	closed      bool
}

type toolBridge struct {
	ctx         context.Context
	cancel      context.CancelFunc
	socket      string
	closeSocket func()
	removeBin   func()
	started     chan struct{}
	executionID string
	serverURL   string
	identity    upstream.Identity

	mu      sync.Mutex
	leader  proc.Identity
	hasLead bool
	cred    [upstream.ToolCredentialSize]byte
	revoked bool
}

// Manager owns active ACP stdio child processes for one daemon boot.
type Manager struct {
	workDir        string
	mu             sync.Mutex
	bridges        map[string]*managedBridge
	canceled       map[string]time.Time
	generation     uint64
	beforeRegister func(string)
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

// NewManager constructs a Manager rooted at workDir.
func NewManager(workDir string) *Manager {
	return &Manager{
		workDir:  workDir,
		bridges:  make(map[string]*managedBridge),
		canceled: make(map[string]time.Time),
	}
}

// SetWorkDir updates the default base directory used to resolve relative ACP working directories.
func (m *Manager) SetWorkDir(dir string) {
	m.mu.Lock()
	m.workDir = dir
	m.mu.Unlock()
}

// Open spawns an external ACP subprocess directly with piped stdin/stdout/stderr.
func (m *Manager) Open(ctx context.Context, bridgeID string, spec OpenSpec, obs Observer) error {
	defer clear(spec.ToolCredential)
	bridgeID = strings.TrimSpace(bridgeID)
	command := strings.TrimSpace(spec.Command)
	if bridgeID == "" || command == "" {
		return errors.New("acp: bridge_id and command are required")
	}
	baseDir, gen, err := m.reserveDir(ctx, bridgeID)
	if err != nil {
		return err
	}
	resolvedDir, err := resolveDir(baseDir, spec.Directories, spec.Dir)
	if err != nil {
		return err
	}
	mb, stdout, stderr, err := startSubprocess(ctx, bridgeID, command, spec, resolvedDir)
	if err != nil {
		return err
	}
	if m.beforeRegister != nil {
		m.beforeRegister(bridgeID)
	}
	if err := m.registerBridge(ctx, mb, gen); err != nil {
		abortStart(mb)
		return err
	}
	go m.supervise(mb, stdout, stderr, obs)
	return nil
}

// Send writes one newline-delimited JSON-RPC frame to the ACP subprocess stdin.
func (m *Manager) Send(bridgeID, line string) error {
	m.mu.Lock()
	mb := m.bridges[bridgeID]
	m.mu.Unlock()
	if mb == nil {
		return fmt.Errorf("acp: bridge %q not found", bridgeID)
	}
	mb.writeMu.Lock()
	defer mb.writeMu.Unlock()
	if mb.closed {
		return fmt.Errorf("acp: bridge %q is closed", bridgeID)
	}
	payload := line
	if !strings.HasSuffix(payload, "\n") {
		payload += "\n"
	}
	_, err := io.WriteString(mb.stdin, payload)
	return err
}

// Close stops and removes one ACP subprocess bridge.
func (m *Manager) Close(bridgeID string) error {
	bridgeID = strings.TrimSpace(bridgeID)
	if bridgeID == "" {
		return nil
	}
	m.mu.Lock()
	mb := m.bridges[bridgeID]
	delete(m.bridges, bridgeID)
	if mb == nil {
		m.recordCanceledLocked(bridgeID)
	}
	m.mu.Unlock()
	if mb == nil {
		return nil
	}
	stopBridge(mb)
	return nil
}

// CloseAll terminates all running ACP subprocesses.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.generation++
	list := make([]*managedBridge, 0, len(m.bridges))
	for id, mb := range m.bridges {
		list = append(list, mb)
		delete(m.bridges, id)
	}
	clear(m.canceled)
	m.mu.Unlock()
	for _, mb := range list {
		stopBridge(mb)
	}
}

// LiveExecutionIDs returns sorted execution IDs of active ACP bridges with managed tool credentials.
func (m *Manager) LiveExecutionIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for _, mb := range m.bridges {
		if mb.executionID == "" {
			continue
		}
		select {
		case <-mb.done:
		default:
			ids = append(ids, mb.executionID)
		}
	}
	slices.Sort(ids)
	return ids
}

func (m *Manager) reserveDir(ctx context.Context, bridgeID string) (string, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if m.consumeCanceledLocked(bridgeID) {
		return "", 0, context.Canceled
	}
	if _, exists := m.bridges[bridgeID]; exists {
		return "", 0, fmt.Errorf("acp: bridge %q already exists", bridgeID)
	}
	return m.workDir, m.generation, nil
}

func (m *Manager) registerBridge(ctx context.Context, mb *managedBridge, expectedGen uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.generation != expectedGen {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.consumeCanceledLocked(mb.id) {
		return context.Canceled
	}
	if _, dup := m.bridges[mb.id]; dup {
		return fmt.Errorf("acp: bridge %q already exists", mb.id)
	}
	m.bridges[mb.id] = mb
	return nil
}

func (m *Manager) recordCanceledLocked(bridgeID string) {
	if m.canceled == nil {
		m.canceled = make(map[string]time.Time)
	}
	now := time.Now()
	cutoff := now.Add(-canceledBridgeTTL)
	for id, ts := range m.canceled {
		if ts.Before(cutoff) {
			delete(m.canceled, id)
		}
	}
	for len(m.canceled) >= maxCanceledBridges {
		var oldestID string
		var oldestTS time.Time
		for id, ts := range m.canceled {
			if oldestID == "" || ts.Before(oldestTS) {
				oldestID, oldestTS = id, ts
			}
		}
		if oldestID == "" {
			break
		}
		delete(m.canceled, oldestID)
	}
	m.canceled[bridgeID] = now
}

func (m *Manager) consumeCanceledLocked(bridgeID string) bool {
	ts, ok := m.canceled[bridgeID]
	if !ok {
		return false
	}
	delete(m.canceled, bridgeID)
	return time.Since(ts) <= canceledBridgeTTL
}

func startSubprocess(ctx context.Context, bridgeID, command string, spec OpenSpec, dir string) (*managedBridge, io.ReadCloser, io.ReadCloser, error) {
	tb, extraOverrides := setupToolBridge(ctx, spec)
	cmd := exec.CommandContext(context.WithoutCancel(ctx), command, spec.Args...) //nolint:gosec // Command and args are explicitly configured by authorized tenant ACP provider settings, never shell-evaluated.
	if dir != "" {
		cmd.Dir = dir
	}
	if tb != nil {
		configureSubprocessSession(cmd)
	}
	cmd.Env = buildSubprocessEnv(spec.BaseEnv, spec.Env, extraOverrides)
	stdin, stdout, stderr, err := openStdioPipes(cmd)
	if err != nil {
		tb.cleanup()
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		tb.cleanup()
		return nil, nil, nil, fmt.Errorf("acp: start %q: %w", command, err)
	}
	return newManagedBridge(bridgeID, cmd, stdin, tb), stdout, stderr, nil
}

func openStdioPipes(cmd *exec.Cmd) (io.WriteCloser, io.ReadCloser, io.ReadCloser, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, nil, fmt.Errorf("acp: stderr pipe: %w", err)
	}
	return stdin, stdout, stderr, nil
}

func newManagedBridge(bridgeID string, cmd *exec.Cmd, stdin io.WriteCloser, tb *toolBridge) *managedBridge {
	execID := ""
	if tb != nil {
		leader, ok := lookupSubprocessLeader(cmd)
		tb.activate(leader, ok)
		execID = tb.executionID
	}
	return &managedBridge{
		id:          bridgeID,
		executionID: execID,
		cmd:         cmd,
		stdin:       stdin,
		tool:        tb,
		done:        make(chan struct{}),
	}
}

func abortStart(mb *managedBridge) {
	mb.tool.revoke()
	_ = mb.stdin.Close()
	if mb.cmd.Process != nil {
		_ = mb.cmd.Process.Kill()
	}
	_ = mb.cmd.Wait()
	mb.tool.cleanup()
}

func (m *Manager) supervise(mb *managedBridge, stdout, stderr io.ReadCloser, obs Observer) {
	defer close(mb.done)
	defer mb.tool.cleanup()

	stderrBuf := &tailBuffer{max: maxStderrTailBytes}
	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(stderrBuf, stderr)
	}()
	go func() {
		defer ioWG.Done()
		streamLines(mb.id, stdout, obs.OnLine)
	}()

	ioWG.Wait()
	waitErr := mb.cmd.Wait()
	mb.tool.revoke()

	m.mu.Lock()
	if m.bridges[mb.id] == mb {
		delete(m.bridges, mb.id)
	}
	m.mu.Unlock()

	exitCode, msg := formatExit(waitErr, stderrBuf.String())
	if obs.OnExit != nil {
		obs.OnExit(mb.id, exitCode, msg)
	}
}

func streamLines(bridgeID string, stdout io.Reader, onLine func(string, string)) {
	reader := bufio.NewReaderSize(stdout, 64*1024)
	var acc bytes.Buffer
	for {
		fragment, isPrefix, err := reader.ReadLine()
		if len(fragment) > 0 && acc.Len()+len(fragment) <= maxLineBytes {
			acc.Write(fragment)
		}
		if !isPrefix && acc.Len() > 0 {
			if onLine != nil {
				onLine(bridgeID, acc.String())
			}
			acc.Reset()
		}
		if err != nil {
			if acc.Len() > 0 && onLine != nil {
				onLine(bridgeID, acc.String())
			}
			return
		}
	}
}

func formatExit(waitErr error, stderrTail string) (*int32, string) {
	var exitCode *int32
	msg := ""
	if waitErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			rawCode := max(math.MinInt32, min(math.MaxInt32, exitErr.ExitCode()))
			code := int32(rawCode)
			exitCode = &code
		}
		msg = waitErr.Error()
	} else {
		zero := int32(0)
		exitCode = &zero
	}
	if tail := strings.TrimSpace(stderrTail); tail != "" {
		if msg != "" {
			msg += "\nstderr: " + tail
		} else {
			msg = tail
		}
	}
	return exitCode, msg
}

func stopBridge(mb *managedBridge) {
	mb.tool.revoke()
	mb.writeMu.Lock()
	mb.closed = true
	_ = mb.stdin.Close()
	mb.writeMu.Unlock()

	select {
	case <-mb.done:
		return
	case <-time.After(closeKillGrace):
	}
	if mb.cmd.Process != nil {
		_ = mb.cmd.Process.Kill()
	}
	<-mb.done
}

func setupToolBridge(ctx context.Context, spec OpenSpec) (*toolBridge, []string) {
	if len(spec.ToolCredential) == 0 {
		return nil, nil
	}
	if !upstream.SupportsCLI ||
		!upstream.ValidToolCredential(spec.ToolCredential) ||
		!toolipc.ValidBaseURL(spec.ServerURL) ||
		strings.TrimSpace(spec.ExecutionID) == "" ||
		spec.Identity.TenantID == "" ||
		spec.Identity.WorkspaceID == "" ||
		ctx.Err() != nil {
		return nil, nil
	}
	toolCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	tb := &toolBridge{
		ctx:         toolCtx,
		cancel:      cancel,
		started:     make(chan struct{}),
		executionID: spec.ExecutionID,
		serverURL:   spec.ServerURL,
		identity:    spec.Identity,
		cred:        [upstream.ToolCredentialSize]byte(spec.ToolCredential),
	}
	socket, stop, err := toolipc.Serve(toolCtx, tb.invoke)
	if err != nil {
		tb.cleanup()
		return nil, nil
	}
	tb.socket = socket
	tb.closeSocket = sync.OnceFunc(stop)
	removeBin, err := installManagedMemoh(filepath.Dir(socket))
	if err != nil {
		tb.cleanup()
		return nil, nil
	}
	tb.removeBin = removeBin
	overrides := []string{
		"PATH=" + filepath.Dir(socket),
		toolipc.SocketEnv + "=" + socket,
		toolipc.ExecutionIDEnv + "=" + spec.ExecutionID,
	}
	return tb, overrides
}

func installManagedMemoh(dir string) (func(), error) {
	self, err := trustedpath.Executable()
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if err := root.Symlink(self, "memoh"); err != nil {
		_ = root.Close()
		return nil, err
	}
	return sync.OnceFunc(func() {
		_ = root.Remove("memoh")
		_ = root.Close()
		_ = os.Remove(dir)
	}), nil
}

func buildSubprocessEnv(baseEnv, extraEnv, toolOverrides []string) []string {
	env := slices.Clone(baseEnv)
	if env == nil {
		env = sanitizeDefaultEnv(os.Environ())
	}
	// Always block inherited personal profiles inside managed ACP subprocesses.
	if !slices.ContainsFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "MEMOH_NO_PROFILE")
	}) {
		env = append(env, "MEMOH_NO_PROFILE=1")
	}
	for _, entry := range extraEnv {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" || strings.ContainsRune(entry, 0) || toolipc.ReservedEnv(strings.ToUpper(name)) {
			continue
		}
		env = setEnvEntry(env, name, entry)
	}
	for _, entry := range toolOverrides {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(name, "PATH") {
			cur := lookupEnvValue(env, "PATH")
			if cur != "" {
				value = value + string(os.PathListSeparator) + cur
			}
			env = setEnvEntry(env, "PATH", "PATH="+value)
			continue
		}
		env = setEnvEntry(env, name, entry)
	}
	return env
}

func sanitizeDefaultEnv(raw []string) []string {
	out := make([]string, 0, len(raw)+1)
	for _, entry := range raw {
		name, _, _ := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if key == "MEMOH_SERVER" || key == "MEMOH_TENANT" || key == "MEMOH_TEAM" || toolipc.ReservedEnv(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func lookupEnvValue(env []string, key string) string {
	for _, entry := range slices.Backward(env) {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func setEnvEntry(env []string, key, full string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, full)
}

func (t *toolBridge) activate(leader proc.Identity, ok bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.leader = leader
	t.hasLead = ok
	t.mu.Unlock()
	close(t.started)
}

func (t *toolBridge) revoke() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.revoked = true
	clear(t.cred[:])
	t.mu.Unlock()
	t.cancel()
	if t.closeSocket != nil {
		t.closeSocket()
	}
}

func (t *toolBridge) cleanup() {
	if t == nil {
		return
	}
	t.revoke()
	if t.removeBin != nil {
		t.removeBin()
	}
}

func (t *toolBridge) invoke(ctx context.Context) (toolipc.Grant, error) {
	select {
	case <-t.started:
	case <-t.ctx.Done():
		return toolipc.Grant{}, toolipc.ErrDenied
	case <-ctx.Done():
		return toolipc.Grant{}, toolipc.ErrUnavailable
	}
	if t.ctx.Err() != nil {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	if ctx.Err() != nil {
		return toolipc.Grant{}, toolipc.ErrUnavailable
	}
	t.mu.Lock()
	leader := t.leader
	hasLead := t.hasLead
	t.mu.Unlock()
	if !hasLead || !validToolPeer(ctx, leader) {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	t.mu.Lock()
	revoked := t.revoked
	cred := t.cred
	t.mu.Unlock()
	if revoked || t.ctx.Err() != nil {
		clear(cred[:])
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	encoded, ok := toolipc.EncodeCredential(cred[:])
	clear(cred[:])
	if !ok {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	if !validToolPeer(ctx, leader) {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	return toolipc.Grant{
		BaseURL:     t.serverURL,
		Credential:  encoded,
		ExecutionID: t.executionID,
		WorkspaceID: t.identity.WorkspaceID,
		TenantID:    t.identity.TenantID,
	}, nil
}

func resolveDir(base string, dirs []string, dir string) (string, error) {
	cur := base
	for _, d := range dirs {
		cur = joinDir(cur, d)
	}
	cur = joinDir(cur, dir)
	if cur == "" {
		return "", nil
	}
	info, err := os.Stat(cur)
	if err != nil {
		return "", fmt.Errorf("acp: working directory %q: %w", cur, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("acp: working directory %q is not a directory", cur)
	}
	return cur, nil
}

func joinDir(base, next string) string {
	next = strings.TrimSpace(next)
	if next == "" || next == "." {
		return base
	}
	if filepath.IsAbs(next) || base == "" {
		return filepath.Clean(next)
	}
	return filepath.Clean(filepath.Join(base, next))
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
