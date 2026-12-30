package process

import (
	"context"
	"testing"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type clientRangeReader struct {
	Daemon
	read func(context.Context, ReadOutputRequest) (domain.OutputChunk, error)
}

func (d clientRangeReader) ReadOutput(ctx context.Context, req ReadOutputRequest) (domain.OutputChunk, error) {
	return d.read(ctx, req)
}

func TestClientOutputPreservesGapWithEndOrLimit(t *testing.T) {
	t.Parallel()
	for _, eof := range []bool{true, false} {
		chunk := public.Output{Offset: 42, Data: []byte("ab"), Segments: []public.OutputSegment{{Stream: public.StreamStdout, Length: 1}, {Stream: public.StreamStderr, Length: 1}}, Lost: 42, EOF: eof}
		r, err := mapClientRange(t.Context(), sessionpub.ClientOutputRange{}, chunk, 2, nil)
		if err != nil || !r.Lost || r.EOF != eof || r.Truncated == eof || r.Offset != 42 || r.NextOffset != 44 ||
			!(sessionpub.ClientOutput{Stdout: r}).Valid() {
			t.Fatalf("gap lost its range boundary: %+v, %v", r, err)
		}
	}
}

func TestClientOutputGrantsOnlyTheRequestedRange(t *testing.T) {
	t.Parallel()
	attempt := domain.Execution{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewExecutionID(), Initiator: uuid.NewV7(),
		CredentialID: domain.NewCredentialID(), BootSequence: 4, SpawnMayHaveBeenSent: true,
		Result: &domain.ExecutionResult{Result: domain.ResultExit, StdoutOffset: new(int64(8))},
	}
	access := shared.ForwardAccess{Tenant: attempt.TenantID, Principal: attempt.Initiator, Revision: 3}
	access.Scope = domain.Caller{MemberID: attempt.Initiator, Session: true}
	intent := sessionpub.OutputIntent{ActorID: attempt.Initiator, Offset: 6}
	reads := 0
	var previous ReadOutputRequest
	d := clientRangeReader{read: func(ctx context.Context, req ReadOutputRequest) (domain.OutputChunk, error) {
		if _, active := previous.ClientAccess(); active {
			t.Fatal("range grant survived its read")
		}
		previous = req
		reads++
		if _, login := authctx.FromContext(ctx); login {
			t.Fatal("a range grant became a login")
		}
		if got, ok := req.ClientAccess(); !ok || got != access {
			t.Fatal("forwarding lost the original execution grant")
		}
		for _, change := range []func(*ReadOutputRequest){
			func(r *ReadOutputRequest) { r.TenantID = uuid.NewV7() },
			func(r *ReadOutputRequest) { r.WorkspaceID = public.NewWorkspaceID() },
			func(r *ReadOutputRequest) { r.ExecutionID = domain.NewExecutionID() },
			func(r *ReadOutputRequest) { r.CredentialID = domain.NewCredentialID() },
			func(r *ReadOutputRequest) { r.BootSequence++ },
			func(r *ReadOutputRequest) { r.Offset++ },
			func(r *ReadOutputRequest) { r.Limit++ },
		} {
			other := req
			change(&other)
			if _, ok := other.ClientAccess(); !other.HasClientAccess() || ok {
				t.Fatal("forwarding granted a different range")
			}
		}
		if req.Offset != 6 || req.Limit <= 0 {
			t.Fatalf("unexpected range request: offset=%d limit=%d", req.Offset, req.Limit)
		}
		return domain.OutputChunk{Data: []byte("ok"), Segments: []public.OutputSegment{{Stream: public.StreamStderr, Length: 2}}, Offset: 6, NextOffset: 8, EOF: true}, nil
	}}
	s := New(Dependencies{Daemon: d})
	out, err := s.readClientOutput(t.Context(), attempt, access, intent)
	if _, active := previous.ClientAccess(); active {
		t.Fatal("range grant survived delivery")
	}
	if err != nil || reads != 1 || !out.Valid() || !out.Stdout.EOF || string(out.Stdout.Data) != "ok" || out.Stdout.NextOffset != 8 || out.Stdout.Segments[0].Stream != public.StreamStderr {
		t.Fatalf("unexpected client output: reads=%d out=%+v err=%v", reads, out, err)
	}
}
