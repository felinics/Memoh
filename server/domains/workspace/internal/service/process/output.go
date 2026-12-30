package process

import (
	"context"
	"errors"
	"iter"
	"math"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func (p *processHandle) Output(ctx context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		if !p.reading.CompareAndSwap(false, true) {
			yield(public.Output{}, public.ErrAlreadyReading)
			return
		}
		defer p.reading.Store(false)
		readCtx, cancel := p.operation(ctx)
		defer cancel()
		if err := p.readStream(readCtx, yield); err != nil {
			yield(public.Output{}, err)
		}
	}
}

func (p *processHandle) readStream(ctx context.Context, yield func(public.Output, error) bool) error {
	var delay time.Duration
	for {
		done, err := p.readStreamStep(ctx, &delay, yield)
		if err != nil || done {
			return err
		}
	}
}

func (p *processHandle) readStreamStep(ctx context.Context, delay *time.Duration, yield func(public.Output, error) bool) (bool, error) {
	if err := context.Cause(ctx); err != nil {
		return true, err
	}
	t, done, err := p.checkStreamState(ctx)
	if err != nil || done {
		return true, err
	}
	offset := p.offset.Load()
	chunk, err := p.workspace.readAuthorizedOutput(ctx, t, func() (public.Output, error) {
		return p.svc.readRange(ctx, t, offset, 64<<10, nil)
	})
	if err != nil {
		return true, mapStreamReadErr(ctx, t, err)
	}
	if len(chunk.Data) > 0 || chunk.Lost > 0 {
		if err = p.commitOffset(ctx, chunk.Offset+int64(len(chunk.Data))); err != nil {
			return true, err
		}
		if !yield(chunk, nil) {
			return true, nil
		}
		if chunk.EOF {
			return true, outputEndError(t.Result, p.offset.Load())
		}
		*delay = 0
		return false, nil
	}
	return p.finishEmptyStreamRead(ctx, t, chunk, delay)
}

func (p *processHandle) checkStreamState(ctx context.Context) (domain.Execution, bool, error) {
	rec, err := p.current(ctx)
	if err != nil {
		return domain.Execution{}, true, processError(ctx, err)
	}
	t := rec.Execution
	if t.Result == nil {
		return t, false, nil
	}
	if _, err = processState(t.Result); err != nil {
		return domain.Execution{}, true, err
	}
	return t, t.Result.Result == domain.ResultCanceled, nil
}

func mapStreamReadErr(ctx context.Context, t domain.Execution, err error) error {
	if errors.Is(err, public.ErrOutputLost) && t.Result != nil {
		return public.ErrOutputLost
	}
	return processError(ctx, err)
}

func outputEndError(result *domain.ExecutionResult, offset int64) error {
	if result != nil && (result.OutputMayBeIncomplete || result.StdoutOffset == nil || *result.StdoutOffset > offset) {
		return public.ErrOutputLost
	}
	return nil
}

func (p *processHandle) finishEmptyStreamRead(ctx context.Context, t domain.Execution, chunk public.Output, delay *time.Duration) (bool, error) {
	if chunk.EOF || t.Result != nil {
		return true, outputEndError(t.Result, p.offset.Load())
	}
	if err := p.pollDelay(ctx, delay); err != nil {
		return true, err
	}
	return false, nil
}

func outputRequest(t domain.Execution, offset int64, limit int32) ReadOutputRequest {
	return ReadOutputRequest{
		BootSequence: t.BootSequence, TenantID: t.TenantID, WorkspaceID: t.WorkspaceID,
		ExecutionID: t.ID, CredentialID: t.CredentialID, Offset: offset, Limit: limit,
	}
}

// readRange fetches one slice across all streams from the daemon ring buffer and
// preserves any explicit gap where the returned Offset exceeds the requested offset.
func (s *Service) readRange(ctx context.Context, t domain.Execution, offset, limit int64, access *shared.ForwardAccess) (public.Output, error) {
	if limit < 1 || limit > 1<<20 {
		return public.Output{}, public.ErrOutputLost
	}
	if s.daemon == nil {
		return public.Output{}, public.ErrUnsupported
	}
	readCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	req := outputRequest(t, offset, int32(limit))
	if access != nil {
		req = req.WithClientAccess(readCtx, *access)
	}
	chunk, err := s.daemon.ReadOutput(readCtx, req)
	if err != nil {
		if hasCode(err, public.CodeNotFound) {
			return public.Output{}, public.ErrOutputLost
		}
		return public.Output{}, processError(ctx, err)
	}
	n := int64(len(chunk.Data))
	if n > limit || chunk.Offset < offset || chunk.Offset > math.MaxInt64-n || chunk.NextOffset != chunk.Offset+n ||
		!public.ValidSegments(chunk.Segments, len(chunk.Data)) {
		if req.HasClientAccess() {
			return public.Output{}, ErrCommandUnreadable
		}
		return public.Output{}, public.ErrOutputLost
	}
	return public.Output{
		Data:     chunk.Data,
		Segments: chunk.Segments,
		Offset:   chunk.Offset,
		Lost:     chunk.Offset - offset,
		EOF:      chunk.EOF,
	}, nil
}
