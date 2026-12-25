package process

import (
	"context"
	"iter"
	"math"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type userYield func(public.Output, error) bool

func (p *userProcess) Output(ctx context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		if !p.reading.CompareAndSwap(false, true) {
			yield(public.Output{}, public.ErrAlreadyReading)
			return
		}
		defer p.reading.Store(false)
		readCtx, cancel := p.operation(ctx)
		defer cancel()
		var err error
		if p.viewer.ViewerID != uuid.Nil() {
			err = p.readViewer(readCtx, yield)
		} else {
			err = p.readPipes(readCtx, yield)
		}
		if err != nil {
			yield(public.Output{}, err)
		}
	}
}

func (p *userProcess) readViewer(ctx context.Context, yield userYield) error {
	cursor := p.Offsets()[public.StreamTerminal]
	if cursor < 0 {
		return public.ErrOutputLost
	}
	after := uint64(cursor)
	var delay time.Duration
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		frame, err := p.viewerFrame(ctx, after)
		switch {
		case hasCode(err, public.CodeInvalidInput), frame.SnapshotRequired:
			return public.ErrOutputLost
		case err != nil:
			return processError(ctx, err)
		case frame.EOF:
			return nil
		case frame.Seq == 0:
			if delayErr := p.pollDelay(ctx, &delay); delayErr != nil {
				return delayErr
			}
			continue
		case frame.Seq != after+1 || frame.Seq > math.MaxInt64:
			return public.ErrOutputLost
		}
		after, delay = frame.Seq, 0
		if err = p.advance(ctx, public.StreamTerminal, int64(frame.Seq)); err != nil {
			return err
		}
		if len(frame.Output) > 0 && !yield(public.Output{Stream: public.StreamTerminal, Offset: int64(frame.Seq), Data: frame.Output}, nil) {
			return nil
		}
	}
}

// A recorded exit is independent of the last buffered PTY record. Keep
// draining the original feed until EOF, or surface an explicit gap.
func (p *userProcess) viewerFrame(ctx context.Context, after uint64) (domain.ViewerFrame, error) {
	t, err := p.current(ctx)
	if err != nil {
		return domain.ViewerFrame{}, err
	}
	if t.Result != nil {
		if _, err = userProcessState(t.Result); err != nil {
			return domain.ViewerFrame{}, err
		}
		if t.Result.Result == domain.ResultCanceled {
			return domain.ViewerFrame{EOF: true}, nil
		}
	}
	readCtx, cancel := context.WithTimeout(ctx, p.svc.timing.Reply)
	defer cancel()
	frame, err := p.svc.viewers.ReadViewer(readCtx, t, after)
	if hasCode(err, public.CodeNotFound) {
		return domain.ViewerFrame{}, public.ErrOutputLost
	}
	return frame, viewerError(err)
}

// Read one chunk per stream per pass so continuous stdout cannot starve stderr.
// Only a committed end offset can turn an empty pipe read into EOF.
func (p *userProcess) readPipes(ctx context.Context, yield userYield) error {
	var delay time.Duration
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		t, err := p.current(ctx)
		if err != nil {
			return processError(ctx, err)
		}
		if t.Result != nil {
			if _, err = userProcessState(t.Result); err != nil {
				return err
			}
			if t.Result.Result == domain.ResultCanceled {
				return nil
			}
		}
		advanced, stopped, err := p.readPass(ctx, t, yield)
		if err != nil || stopped {
			return err
		}
		if advanced {
			delay = 0
			continue
		}
		if t.Result != nil {
			if t.Result.OutputMayBeIncomplete {
				return public.ErrOutputLost
			}
			return nil
		}
		if err := p.pollDelay(ctx, &delay); err != nil {
			return err
		}
	}
}

func (p *userProcess) readPass(ctx context.Context, t domain.Terminal, yield userYield) (bool, bool, error) {
	advanced := false
	for _, stream := range []public.Stream{public.StreamStdout, public.StreamStderr} {
		chunk, err := p.readPipe(ctx, t, stream)
		if err != nil {
			return false, false, err
		}
		if len(chunk.Data) == 0 {
			continue
		}
		advanced = true
		if err = p.advance(ctx, stream, chunk.Offset+int64(len(chunk.Data))); err != nil {
			return false, false, err
		}
		if !yield(chunk, nil) {
			return true, true, nil
		}
	}
	return advanced, false, nil
}

func (p *userProcess) readPipe(ctx context.Context, t domain.Terminal, stream public.Stream) (public.Output, error) {
	if err := context.Cause(ctx); err != nil {
		return public.Output{}, err
	}
	p.mu.Lock()
	offset := p.offsets[stream]
	p.mu.Unlock()
	limit := int64(64 << 10)
	if t.Result != nil {
		end := t.Result.StdoutOffset
		if stream == public.StreamStderr {
			end = t.Result.StderrOffset
		}
		if end == nil || *end < offset {
			return public.Output{}, public.ErrOutputLost
		}
		limit = min(limit, *end-offset)
		if limit == 0 {
			return public.Output{}, nil
		}
	}
	return p.readPipeRange(ctx, t, stream, offset, limit)
}

// readPipeRange validates the response for both live and independent reads.
// The caller bounds the range by the known end of a completed pipe.
func (p *userProcess) readPipeRange(ctx context.Context, t domain.Terminal, stream public.Stream, offset, limit int64) (public.Output, error) {
	if limit < 1 || limit > 64<<10 {
		return public.Output{}, public.ErrOutputLost
	}
	if p.svc.daemon == nil {
		return public.Output{}, public.ErrUnsupported
	}
	readCtx, cancel := context.WithTimeout(ctx, p.svc.timing.Reply)
	defer cancel()
	data, err := p.svc.daemon.ReadOutput(readCtx, ReadOutputRequest{TenantID: t.TenantID, WorkspaceID: t.WorkspaceID, TerminalID: t.ID, CredentialID: t.CredentialID, Channel: domain.Channel(stream), Offset: offset, Limit: int32(limit)})
	if err != nil {
		if hasCode(err, public.CodeNotFound) {
			return public.Output{}, public.ErrOutputLost
		}
		return public.Output{}, processError(ctx, err)
	}
	n := int64(len(data.Data))
	if n > limit || offset > math.MaxInt64-n || data.NextOffset != offset+n || n == 0 && t.Result != nil {
		return public.Output{}, public.ErrOutputLost
	}
	return public.Output{Stream: stream, Offset: offset, Data: data.Data}, nil
}
