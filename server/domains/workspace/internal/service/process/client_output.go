package process

import (
	"context"
	"errors"
	"io/fs"
	"math"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// ReadClientOutput checks the original source before reading the output
// shared by all streams and again before delivering the summary and range together.
func (s *Service) ReadClientOutput(ctx context.Context, req sessionpub.ExecutionRequest, intent sessionpub.OutputIntent, verify func(context.Context) error) (sessionpub.OutputResult, error) {
	var empty sessionpub.OutputResult
	if intent.Offset < 0 {
		return empty, shared.Forbidden()
	}
	execution := newClientExecution(req, intent.ActorID)
	var rec TerminalRecord
	if err := s.inspectClient(ctx, &execution, &rec); err != nil {
		return empty, err
	}
	output, err := s.readClientOutput(ctx, rec.Execution, execution.access, intent)
	if err != nil {
		return empty, err
	}
	result, err := s.deliverClientSummary(ctx, execution, rec, verify)
	if err != nil {
		return empty, err
	}
	return sessionpub.OutputResult{Execution: result, Output: output}, nil
}

func (s *Service) readClientOutput(ctx context.Context, t domain.Execution, access shared.ForwardAccess, intent sessionpub.OutputIntent) (sessionpub.ClientOutput, error) {
	stdout, err := s.clientRange(ctx, t, access, intent.Offset)
	if err != nil {
		return sessionpub.ClientOutput{}, err
	}
	out := sessionpub.ClientOutput{Stdout: stdout}
	if !out.Valid() {
		return sessionpub.ClientOutput{}, shared.Forbidden()
	}
	return out, nil
}

func (s *Service) clientRange(ctx context.Context, t domain.Execution, access shared.ForwardAccess, offset int64) (sessionpub.ClientOutputRange, error) {
	r := sessionpub.ClientOutputRange{Offset: offset, NextOffset: offset}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	limit := min(int64(sessionpub.MaxClientOutputBytes), math.MaxInt64-offset)
	if limit == 0 || (!t.SpawnMayHaveBeenSent && t.Result == nil) {
		r.Unavailable = true
		return r, nil
	}
	if err := validateOutputRange(offset, limit); err != nil {
		return r, err
	}
	chunk, err := s.readRange(ctx, t, offset, limit, &access)
	return mapClientRange(ctx, r, chunk, limit, err)
}

func mapClientRange(ctx context.Context, r sessionpub.ClientOutputRange, chunk public.Output, limit int64, err error) (sessionpub.ClientOutputRange, error) {
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	if err == nil {
		r.Offset = chunk.Offset
		r.Data = chunk.Data
		r.Segments = chunk.Segments
		r.NextOffset = chunk.Offset + int64(len(chunk.Data))
		r.Lost = chunk.Lost > 0
		r.EOF = chunk.EOF
		r.Truncated = !chunk.EOF && (int64(len(chunk.Data)) == limit || len(chunk.Segments) == public.MaxOutputSegments)
		return r, nil
	}
	if clientOutputDenied(err) {
		return r, shared.Forbidden()
	}
	if errors.Is(err, public.ErrOutputLost) || hasCode(err, public.CodeOutputLost) {
		r.Lost = true
		return r, nil
	}
	r.Unavailable = true
	return r, nil
}

func clientOutputDenied(err error) bool {
	if e, ok := errors.AsType[*apperr.Error](err); ok {
		switch e.Code {
		case public.CodeAccessRevoked, public.CodeCredentialRevoked, public.CodeCredentialRequired, public.CodeWorkspaceDisabled,
			public.CodeWorkspaceMismatch, public.CodeWorkspaceRestarted:
			return true
		}
		if e.Kind == apperr.KindPermissionDenied || e.Kind == apperr.KindUnauthenticated {
			return true
		}
	}
	return errors.Is(err, public.ErrAccessRevoked) || errors.Is(err, public.ErrWorkspaceRestarted) ||
		errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrCommandUnreadable)
}
