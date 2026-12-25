package process

import (
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// A detached Go viewer can be used for a later session. Never retain a
// principal, process, tenant, or output in an idle slot. The link namespaces
// each ID by principal and the daemon orders updates by session, then sequence.
type viewerSlot struct {
	id      uuid.UUID
	session int64
}

// binding is checked against every read and under the lock on a kill.
type binding struct {
	workspace public.WorkspaceID
	created   time.Time
	ref       public.ProcessRef
}

// userProcess is one local attachment. Detaching it does not cancel the
// command or affect a second attachment to the same terminal.
type userProcess struct {
	workspace   *userWorkspace
	binding     binding
	svc         *Service
	key         domain.GetTerminalInput
	life        context.Context
	stop        context.CancelCauseFunc
	reading     atomic.Bool
	pipe        bool
	inputClosed atomic.Bool
	mu          sync.Mutex
	offsets     public.Offsets
	viewer      domain.UpdateViewerInput
}

// BindProcess adapts a terminal already authorized for this caller. It never
// creates a command, starts a reader, or changes the process on attachment.
func (s *Service) BindProcess(t domain.Terminal, from public.Offsets, principal uuid.UUID) (public.Process, error) {
	return s.bindProcess(t, from, principal, nil)
}

func (s *Service) bindProcess(t domain.Terminal, from public.Offsets, principal uuid.UUID, workspace *userWorkspace) (public.Process, error) {
	offsets := public.Offsets{public.StreamStdout: 0, public.StreamStderr: 0}
	var viewer domain.UpdateViewerInput
	if t.PTY.Enabled() {
		if !t.PTY.Valid() || principal == uuid.Nil() || s.viewers == nil {
			return nil, public.ErrUnsupported
		}
		offsets = public.Offsets{public.StreamTerminal: 0}
	}
	for stream, cursor := range from {
		if _, ok := offsets[stream]; !ok || cursor < 0 {
			return nil, public.ErrUnsupported
		}
		offsets[stream] = cursor
	}
	if t.PTY.Enabled() {
		slot := s.acquireViewer()
		viewer = domain.UpdateViewerInput{TenantID: t.TenantID, TerminalID: t.ID, PrincipalID: principal, ViewerID: slot.id, Session: slot.session}
	}
	life, stop := context.WithCancelCause(context.Background())
	return &userProcess{workspace: workspace, pipe: t.Stdin && !t.PTY.Enabled(), binding: binding{workspace: t.WorkspaceID, created: t.CreatedAt, ref: t.Ref}, svc: s, key: domain.GetTerminalInput{TenantID: t.TenantID, TerminalID: t.ID}, life: life, stop: stop, offsets: offsets, viewer: viewer}, nil
}

func (s *Service) acquireViewer() viewerSlot {
	select {
	case slot := <-s.viewerSlots:
		return slot
	default:
		return viewerSlot{id: uuid.NewV7(), session: 1}
	}
}

func (p *userProcess) Ref() public.ProcessRef { return p.binding.ref }

func (p *userProcess) Offsets() public.Offsets {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.offsets)
}

func (p *userProcess) Wait(ctx context.Context) (*public.ProcessState, error) {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	var delay time.Duration
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		t, err := p.current(ctx)
		if err != nil {
			return nil, processError(ctx, err)
		}
		if t.Result != nil {
			return userProcessState(t.Result)
		}
		if err := p.pollDelay(ctx, &delay); err != nil {
			return nil, err
		}
	}
}

func userProcessState(r *domain.TerminalResult) (*public.ProcessState, error) {
	state := &public.ProcessState{ExitCode: -1, Signal: r.Signal, TerminationReason: string(r.Result), OutputIncomplete: r.OutputMayBeIncomplete}
	switch r.Result {
	case domain.ResultLost:
		return nil, public.ErrOutcomeUnknown
	case domain.ResultStartFailed:
		return nil, public.ErrStartFailed
	case domain.ResultExit:
		state.TerminationReason = "exited"
		if r.ExitCode != nil {
			state.ExitCode = int(*r.ExitCode)
		}
	case domain.ResultKill, domain.ResultTimeout, domain.ResultDied, domain.ResultCanceled:
	default:
		return nil, public.ErrOutcomeUnknown
	}
	return state, nil
}

func (p *userProcess) Kill(ctx context.Context) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	_, err := p.svc.killBound(ctx, p.key, p.binding)
	return processError(ctx, err)
}

func (p *userProcess) SendInput(ctx context.Context, data []byte) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if p.pipe {
		return p.pipeInput(ctx, data, false)
	}
	if p.viewer.ViewerID == uuid.Nil() || len(data) > domain.MaxWriteBytes {
		return public.ErrUnsupported
	}
	if len(data) == 0 {
		return nil
	}
	t, err := p.current(ctx)
	if err != nil {
		return processError(ctx, err)
	}
	outcome, err := p.svc.SendPTYInput(ctx, t, uuid.NewV7(), data)
	if err != nil {
		return processError(ctx, err)
	}
	switch outcome {
	case domain.WriteOK:
		return nil
	case domain.WriteFailed:
		return io.ErrClosedPipe
	default:
		return public.ErrOutcomeUnknown
	}
}

func (p *userProcess) CloseStdin(ctx context.Context) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if !p.pipe {
		return public.ErrUnsupported
	}
	return p.pipeInput(ctx, nil, true)
}

func (p *userProcess) Resize(ctx context.Context, size public.TerminalSize) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if p.viewer.ViewerID == uuid.Nil() || size.Rows < 1 || size.Rows > domain.MaxPTYDimension || size.Columns < 1 || size.Columns > domain.MaxPTYDimension {
		return public.ErrUnsupported
	}
	p.mu.Lock()
	if p.life.Err() != nil {
		p.mu.Unlock()
		return public.ErrDetached
	}
	p.viewer.Seq++
	update := p.viewer
	p.mu.Unlock()
	update.Size = domain.PTYSize{Rows: int32(size.Rows), Cols: int32(size.Columns)}
	return processError(ctx, p.update(ctx, update))
}

func (p *userProcess) Detach() {
	p.mu.Lock()
	if p.life.Err() != nil {
		p.mu.Unlock()
		return
	}
	p.stop(public.ErrDetached)
	update := p.viewer
	p.mu.Unlock()
	if update.ViewerID != uuid.Nil() && update.Session < math.MaxInt64 {
		select {
		case p.svc.viewerSlots <- viewerSlot{id: update.ViewerID, session: update.Session + 1}:
		default:
		}
	}
	if update.Seq == 0 {
		return
	}
	// A resize in flight may arrive after this update. Its lower sequence
	// cannot bring this viewer back. A lost detach expires with its lease.
	update.Seq++
	update.Detach = true
	ctx, cancel := context.WithTimeout(context.Background(), p.svc.timing.Reply)
	defer cancel()
	_ = p.update(ctx, update)
}

// Commit a cursor only after checking delivery, not when fetching a chunk.
func (p *userProcess) advance(ctx context.Context, stream public.Stream, offset int64) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if p.workspace != nil {
		if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
			return err
		}
	}
	// The previous stream may already have been delivered when the original
	// credential was revoked. A cache hit alone cannot authorize the next one.
	if _, err := p.current(ctx); err != nil {
		return processError(ctx, err)
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offsets[stream] = offset
	return nil
}

// A blocked read or wait belongs to both the caller and this attachment.
func (p *userProcess) operation(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(p.life, func() { cancel(public.ErrDetached) })
	if p.life.Err() != nil {
		cancel(public.ErrDetached)
	}
	return ctx, func() { stop(); cancel(nil) }
}

func processError(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case errors.Is(err, ErrBootChanged), hasCode(err, public.CodeSuperseded):
		return public.ErrWorkspaceRestarted
	case hasCode(err, public.CodeNotFound):
		return public.ErrProcessNotFound
	case hasCode(err, public.CodeProtocolUnsupported):
		return public.ErrUnsupported
	case errors.Is(err, ErrNotConnected), hasCode(err, public.CodeDaemonFailed):
		return public.ErrWorkspaceOffline
	default:
		return err
	}
}

// Back off after empty reads. A quiet process may still be running.
func (p *userProcess) pollDelay(ctx context.Context, delay *time.Duration) error {
	*delay = min(time.Second, max(25*time.Millisecond, *delay*2))
	timer := time.NewTimer(*delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		// A silent process may outlive a grant. Check again before polling it.
		if p.workspace != nil {
			return p.workspace.authorize(ctx, public.PermExecute)
		}
		return nil
	}
}

func (b binding) matches(t domain.Terminal) bool {
	return b.workspace == t.WorkspaceID && b.created.Equal(t.CreatedAt) && b.ref == t.Ref
}

func (p *userProcess) current(ctx context.Context) (domain.Terminal, error) {
	return p.svc.currentBound(ctx, p.key, p.binding)
}

func (s *Service) currentBound(ctx context.Context, key domain.GetTerminalInput, original binding) (domain.Terminal, error) {
	t, err := s.GetTerminal(ctx, key)
	if err == nil && !original.matches(t) {
		return domain.Terminal{}, public.ErrProcessNotFound
	}
	if err == nil && t.AccessRevokedAt != nil {
		return domain.Terminal{}, public.ErrAccessRevoked
	}
	return t, err
}

func (p *userProcess) update(ctx context.Context, in domain.UpdateViewerInput) error {
	t, err := p.current(ctx)
	if err != nil {
		return err
	}
	return p.svc.UpdateProcessViewer(ctx, t, in)
}
