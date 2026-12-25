package process

import (
	"context"
	"io/fs"
	"math"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// ReadOutput authorizes the current caller even if the handle predates a
// permission change. A reference and a cache hit confer no access by themselves.
func (p *authorizedProcess) ReadOutput(ctx context.Context, stream public.Stream, offset, limit int64) (public.Output, error) {
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return public.Output{}, err
	}
	reader, ok := p.Process.(public.OutputReader)
	if !ok {
		return public.Output{}, public.ErrUnsupported
	}
	out, err := reader.ReadOutput(ctx, stream, offset, limit)
	if len(out.Data) > 0 {
		if check := p.workspace.authorize(ctx, public.PermExecute); check != nil {
			return public.Output{}, check
		}
	}
	return out, err
}

// ReadOutput does one bounded read without acquiring the live iterator or
// observing its cursor. PTY records have sequence numbers, not byte offsets.
func (p *userProcess) ReadOutput(ctx context.Context, stream public.Stream, offset, limit int64) (public.Output, error) {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return public.Output{}, err
	}
	if p.viewer.ViewerID != uuid.Nil() || stream != public.StreamStdout && stream != public.StreamStderr {
		return public.Output{}, public.ErrUnsupported
	}
	if offset < 0 || limit <= 0 || offset > math.MaxInt64-limit {
		return public.Output{}, fs.ErrInvalid
	}
	t, err := p.current(ctx)
	if err != nil {
		return public.Output{}, processError(ctx, err)
	}
	out, err := p.history(ctx, t, stream, offset, min(limit, 64<<10))
	if len(out.Data) > 0 {
		if _, check := p.current(ctx); check != nil {
			return public.Output{}, processError(ctx, check)
		}
	}
	return out, err
}

func (p *userProcess) history(ctx context.Context, t domain.Terminal, stream public.Stream, offset, limit int64) (public.Output, error) {
	r := t.Result
	if r == nil {
		return p.readPipeRange(ctx, t, stream, offset, limit)
	}
	if _, err := userProcessState(r); err != nil {
		return public.Output{}, err
	}
	end := r.StdoutOffset
	if stream == public.StreamStderr {
		end = r.StderrOffset
	}
	if r.Result == domain.ResultCanceled {
		// The command never started. Neither channel can contain any bytes.
		end = new(int64)
	}
	if end == nil {
		return public.Output{}, public.ErrOutputLost
	}
	if offset > *end {
		return public.Output{}, fs.ErrInvalid
	}
	chunk := public.Output{Stream: stream, Offset: offset}
	if offset < *end {
		var err error
		chunk, err = p.readPipeRange(ctx, t, stream, offset, min(limit, *end-offset))
		if err != nil {
			return public.Output{}, err
		}
	}
	if offset+int64(len(chunk.Data)) == *end {
		if r.OutputMayBeIncomplete {
			return chunk, public.ErrOutputLost
		}
		chunk.EOF = true
	}
	return chunk, nil
}
