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
	"strings"
	"sync"
	"time"
)

const (
	maxLineBytes       = 4 << 20
	maxStderrTailBytes = 16 << 10
	closeKillGrace     = 2 * time.Second
)

// OpenSpec defines one external ACP subprocess launch (never interpreted through a shell).
type OpenSpec struct {
	Command     string
	Args        []string
	Dir         string
	Directories []string
	Env         []string
}

// Observer receives asynchronous stdout lines and terminal process exit notifications.
type Observer struct {
	OnLine func(bridgeID, line string)
	OnExit func(bridgeID string, exitCode *int32, message string)
}

type managedBridge struct {
	id      string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	done    chan struct{}
	closed  bool
}

// Manager owns active ACP stdio child processes for one daemon boot.
type Manager struct {
	workDir string
	mu      sync.Mutex
	bridges map[string]*managedBridge
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

// NewManager constructs a Manager rooted at workDir.
func NewManager(workDir string) *Manager {
	return &Manager{
		workDir: workDir,
		bridges: make(map[string]*managedBridge),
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
	bridgeID = strings.TrimSpace(bridgeID)
	command := strings.TrimSpace(spec.Command)
	if bridgeID == "" || command == "" {
		return errors.New("acp: bridge_id and command are required")
	}
	baseDir, err := m.reserveDir(bridgeID)
	if err != nil {
		return err
	}
	resolvedDir, err := resolveDir(baseDir, spec.Directories, spec.Dir)
	if err != nil {
		return err
	}
	mb, stdout, stderr, err := startSubprocess(ctx, bridgeID, command, spec.Args, resolvedDir, spec.Env)
	if err != nil {
		return err
	}
	if err := m.registerBridge(mb); err != nil {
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
	m.mu.Lock()
	mb := m.bridges[bridgeID]
	delete(m.bridges, bridgeID)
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
	list := make([]*managedBridge, 0, len(m.bridges))
	for id, mb := range m.bridges {
		list = append(list, mb)
		delete(m.bridges, id)
	}
	m.mu.Unlock()
	for _, mb := range list {
		stopBridge(mb)
	}
}

func (m *Manager) reserveDir(bridgeID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.bridges[bridgeID]; exists {
		return "", fmt.Errorf("acp: bridge %q already exists", bridgeID)
	}
	return m.workDir, nil
}

func (m *Manager) registerBridge(mb *managedBridge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.bridges[mb.id]; dup {
		return fmt.Errorf("acp: bridge %q already exists", mb.id)
	}
	m.bridges[mb.id] = mb
	return nil
}

func startSubprocess(ctx context.Context, bridgeID, command string, args []string, dir string, extraEnv []string) (*managedBridge, io.ReadCloser, io.ReadCloser, error) {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), command, args...) //nolint:gosec // Command and args are explicitly configured by authorized tenant ACP provider settings, never shell-evaluated.
	if dir != "" {
		cmd.Dir = dir
	}
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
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
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("acp: start %q: %w", command, err)
	}
	return &managedBridge{id: bridgeID, cmd: cmd, stdin: stdin, done: make(chan struct{})}, stdout, stderr, nil
}

func abortStart(mb *managedBridge) {
	_ = mb.stdin.Close()
	if mb.cmd.Process != nil {
		_ = mb.cmd.Process.Kill()
	}
	_ = mb.cmd.Wait()
}

func (m *Manager) supervise(mb *managedBridge, stdout, stderr io.ReadCloser, obs Observer) {
	defer close(mb.done)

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
