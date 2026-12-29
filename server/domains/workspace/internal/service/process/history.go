package process

import (
	"context"
	"io/fs"
	"math"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// ReadOutput authorizes the current caller even if the handle predates a
// membership change.
func (p *authorizedProcess) ReadOutput(ctx context.Context, offset, limit int64) (public.Output, error) {
	if err := p.workspace.authorize(ctx); err != nil {
		return public.Output{}, err
	}
	reader, ok := p.Process.(public.OutputReader)
	if !ok {
		return public.Output{}, public.ErrUnsupported
	}
	return reader.ReadOutput(ctx, offset, limit)
}

// ReadOutput does one bounded byte-range read without moving the live iterator cursor.
func (p *processHandle) ReadOutput(ctx context.Context, offset, limit int64) (public.Output, error) {
	ctx, cancel := p.operation(ctx)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return public.Output{}, err
	}
	rec, err := p.current(ctx)
	if err != nil {
		return public.Output{}, processError(ctx, err)
	}
	return p.workspace.readOutput(ctx, rec.Execution, offset, limit)
}

func validateOutputRange(offset, limit int64) error {
	if offset < 0 || limit <= 0 || offset > math.MaxInt64-limit {
		return fs.ErrInvalid
	}
	return nil
}

// Verify the original workspace access, credential source, and attempt after reading bytes.
func (w *workspaceHandle) readAuthorizedOutput(ctx context.Context, t domain.Execution, read func() (public.Output, error)) (public.Output, error) {
	out, err := read()
	if err != nil && len(out.Data) == 0 {
		return out, err
	}
	if check := w.outputSource(ctx, t); check != nil {
		return public.Output{}, check
	}
	return out, err
}
