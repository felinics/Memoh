package execution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

var errToolUnavailable = errors.New("execution: workspace tool unavailable")

type serveTool func(context.Context, toolipc.Handler) (string, func(), error)

// The managed entry shadows older clients for the entire process group,
// independently of the grant. Wait alone only accounts for the leader.
type managedProcess struct {
	Process
	remove func()
}

// toolProcess serves the terminal's restricted tool credential over a private
// local IPC socket bound to the terminal's OS session. The credential stays
// strictly in memory and is zeroed when revoked.
type toolProcess struct {
	managedProcess
	ctx         context.Context
	cancel      context.CancelFunc
	closeSocket func()
	started     chan struct{}
	executionID string
	serverURL   string
	identity    upstream.Identity

	mu      sync.Mutex
	cred    [upstream.ToolCredentialSize]byte
	revoked bool
}

func (p *managedProcess) Kill() error {
	return p.afterStop(p.Process.Kill())
}

func (p *managedProcess) KillGroup() error {
	return p.afterStop(stopWriters(p.Process))
}

func (p *managedProcess) afterStop(err error) error {
	// If termination is uncertain, descendants may still resolve memoh.
	if err == nil {
		p.remove()
	}
	return err
}

func (m *Manager) startHeld(ctx context.Context, req Request, spec proc.Spec) (Process, error) {
	if len(req.ToolCredential) == 0 {
		return m.startWithoutGrant(ctx, spec)
	}
	return m.startWithTool(ctx, req, spec, toolipc.Serve)
}

func (m *Manager) startWithoutGrant(ctx context.Context, spec proc.Spec) (Process, error) {
	if !upstream.SupportsCLI {
		return m.start(ctx, spec)
	}
	dir, err := os.MkdirTemp("/tmp", "memoh-bin-")
	if err != nil {
		return nil, errToolUnavailable
	}
	remove, err := installTool(dir)
	if err != nil {
		_ = os.Remove(dir)
		return nil, errToolUnavailable
	}
	spec.Overrides = toolPath(spec, dir)
	child, err := m.start(ctx, spec)
	if err != nil {
		remove()
		return nil, err
	}
	return &managedProcess{Process: child, remove: remove}, nil
}

func (m *Manager) startWithTool(ctx context.Context, req Request, spec proc.Spec, serve serveTool) (Process, error) {
	if !upstream.SupportsCLI ||
		!upstream.ValidToolCredential(req.ToolCredential) ||
		!toolipc.ValidBaseURL(req.ServerURL) ||
		req.Identity.TenantID == "" ||
		req.Identity.WorkspaceID == "" ||
		ctx.Err() != nil {
		return nil, errToolUnavailable
	}
	toolCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &toolProcess{
		ctx:         toolCtx,
		cancel:      cancel,
		started:     make(chan struct{}),
		executionID: req.ExecutionID,
		serverURL:   req.ServerURL,
		identity:    req.Identity,
		cred:        [upstream.ToolCredentialSize]byte(req.ToolCredential),
	}
	socket, stop, err := serve(toolCtx, p.invoke)
	if stop != nil {
		p.closeSocket = sync.OnceFunc(stop)
	}
	if err == nil {
		p.remove, err = installTool(filepath.Dir(socket))
	}
	if err != nil {
		p.revoke()
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errToolUnavailable
		}
		return m.startWithoutGrant(ctx, spec)
	}
	if ctx.Err() != nil {
		p.revoke()
		p.remove()
		return nil, errToolUnavailable
	}
	spec.Overrides = append(toolPath(spec, filepath.Dir(socket)),
		toolipc.SocketEnv+"="+socket, toolipc.ExecutionIDEnv+"="+req.ExecutionID)
	p.Process, err = m.start(ctx, spec)
	if err != nil {
		p.revoke()
		p.remove()
		return nil, err
	}
	return p, nil
}

func installTool(dir string) (func(), error) {
	self, err := release.Executable()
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

func toolPath(spec proc.Spec, dir string) []string {
	overrides := make([]string, 0, len(spec.Overrides)+3)
	path := ""
	for _, entry := range spec.Env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		}
	}
	for _, entry := range spec.Overrides {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		} else {
			overrides = append(overrides, entry)
		}
	}
	if path != "" {
		dir += string(os.PathListSeparator) + path
	}
	return append(overrides, "PATH="+dir)
}

func (p *toolProcess) Release() error {
	if p.ctx.Err() != nil {
		return &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: errToolUnavailable}
	}
	if err := p.Process.Release(); err != nil {
		p.revoke()
		return err
	}
	close(p.started)
	return nil
}

func (p *toolProcess) Kill() error {
	p.revoke()
	return p.managedProcess.Kill()
}

func (p *toolProcess) KillGroup() error {
	p.revoke()
	return p.managedProcess.KillGroup()
}

func (p *toolProcess) revoke() {
	p.mu.Lock()
	p.revoked = true
	clear(p.cred[:])
	p.mu.Unlock()
	p.cancel()
	if p.closeSocket != nil {
		p.closeSocket()
	}
}

func (p *toolProcess) invoke(ctx context.Context) (toolipc.Grant, error) {
	select {
	case <-p.started:
	case <-p.ctx.Done():
		return toolipc.Grant{}, toolipc.ErrDenied
	case <-ctx.Done():
		return toolipc.Grant{}, toolipc.ErrUnavailable
	}
	if p.ctx.Err() != nil {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	if ctx.Err() != nil {
		return toolipc.Grant{}, toolipc.ErrUnavailable
	}
	if !validToolPeer(ctx, p.Identity()) {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	p.mu.Lock()
	revoked := p.revoked
	cred := p.cred
	p.mu.Unlock()
	if revoked || p.ctx.Err() != nil {
		clear(cred[:])
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	encoded, ok := toolipc.EncodeCredential(cred[:])
	clear(cred[:])
	if !ok {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	if !validToolPeer(ctx, p.Identity()) {
		return toolipc.Grant{}, toolipc.ErrDenied
	}
	return toolipc.Grant{
		BaseURL:     p.serverURL,
		Credential:  encoded,
		ExecutionID: p.executionID,
		WorkspaceID: p.identity.WorkspaceID,
		TenantID:    p.identity.TenantID,
	}, nil
}

func (t *trackedExecution) revokeTool() {
	if p, ok := t.p.(*toolProcess); ok {
		p.revoke()
	}
}
