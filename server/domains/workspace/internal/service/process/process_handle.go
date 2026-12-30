package process

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// processHandle is one local attachment. Detaching it does not cancel the
// command or affect a second attachment to the same process.
type processHandle struct {
	workspace *workspaceHandle
	original  domain.Execution
	svc       *Service
	life      context.Context
	stop      context.CancelCauseFunc
	reading   atomic.Bool
	offset    atomic.Int64
}

// Both spawn and attachment retain the caller and run of the original workspace.
func (w *workspaceHandle) bind(t domain.Execution, from int64) (public.Process, error) {
	if from < 0 {
		return nil, public.ErrUnsupported
	}
	life, stop := context.WithCancelCause(context.Background())
	p := &processHandle{
		workspace: w, svc: w.service, original: t,
		life: life, stop: stop,
	}
	p.offset.Store(from)
	return &authorizedProcess{Process: p, workspace: w}, nil
}

func (p *processHandle) ExecutionID() public.ExecutionID { return p.original.ID }

func (p *processHandle) Offset() int64 { return p.offset.Load() }

func (p *processHandle) Wait(ctx context.Context) (*public.ProcessState, error) {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	var delay time.Duration
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		rec, err := p.current(ctx)
		if err != nil {
			return nil, processError(ctx, err)
		}
		if rec.Result != nil {
			return processState(rec.Result)
		}
		if err := p.pollDelay(ctx, &delay); err != nil {
			return nil, err
		}
	}
}

func processState(r *domain.ExecutionResult) (*public.ProcessState, error) {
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

func (p *processHandle) Kill(ctx context.Context) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	_, err := p.workspace.kill(ctx, p.original, uuid.NewV7().String())
	return processError(ctx, err)
}

func (p *processHandle) SendInput(ctx context.Context, data []byte) error {
	return p.sendInput(ctx, data, false)
}

func (p *processHandle) CloseInput(ctx context.Context) error {
	return p.sendInput(ctx, nil, true)
}

func (p *processHandle) Detach() {
	p.stop(public.ErrDetached)
}

func (p *processHandle) sendInput(ctx context.Context, data []byte, closeInput bool) error {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	rec, err := p.current(ctx)
	if err != nil {
		return processError(ctx, err)
	}
	return p.workspace.sendInput(ctx, rec, data, closeInput, uuid.NewV7())
}

func (p *processHandle) commitOffset(ctx context.Context, offset int64) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	p.offset.Store(offset)
	return nil
}

// A blocked read or wait belongs to both the caller and this attachment.
func (p *processHandle) operation(parent context.Context) (context.Context, context.CancelFunc) {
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
func (p *processHandle) pollDelay(ctx context.Context, delay *time.Duration) error {
	*delay = min(time.Second, max(25*time.Millisecond, *delay*2))
	timer := time.NewTimer(*delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return p.workspace.authorize(ctx)
	}
}

// Never transfer an attachment to another attempt, even if an ID is reused.
func (p *processHandle) current(ctx context.Context) (TerminalRecord, error) {
	rec, err := p.workspace.lookupRecord(ctx, p.original.ID)
	if err != nil {
		return TerminalRecord{}, err
	}
	if !p.original.SameAttempt(rec.Execution) {
		return TerminalRecord{}, public.ErrProcessNotFound
	}
	return rec, nil
}
