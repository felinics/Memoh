package clientconnector

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type inputStub struct {
	sessionpub.WorkspaceOperations
	write func(context.Context, sessionpub.ExecutionRequest) (sessionpub.InputResult, error)
}

func (s inputStub) WriteStdin(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.InputResult, error) {
	return s.write(ctx, req)
}

func TestWorkspaceOperationsWriteStdinRoundTrip(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	for _, outcome := range []string{sessionpub.InputOutcomeOK, sessionpub.InputOutcomeFailed, sessionpub.InputOutcomeUnknown} {
		t.Run(outcome, func(t *testing.T) {
			want := sessionpub.InputResult{ExecutionID: operation.ExecutionID, Outcome: outcome}
			svc := inputStub{write: func(_ context.Context, got sessionpub.ExecutionRequest) (sessionpub.InputResult, error) {
				if got != operation {
					t.Error("write_stdin target changed")
				}
				return want, nil
			}}
			got, err := roundTripClient(t, svc).WriteStdin(t.Context(), operation)
			if err != nil || got != want {
				t.Fatalf("write_stdin result changed: %+v, %v", got, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		result sessionpub.InputResult
		err    error
		want   apperr.Kind
	}{
		{"invalid outcome", sessionpub.InputResult{ExecutionID: operation.ExecutionID, Outcome: "sent"}, nil, apperr.KindPrecondition},
		{"other execution", sessionpub.InputResult{ExecutionID: testOperation().ExecutionID, Outcome: sessionpub.InputOutcomeOK}, nil, apperr.KindPrecondition},
		{"denied", sessionpub.InputResult{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "private diagnostics"), apperr.KindPermissionDenied},
		{"lost reply", sessionpub.InputResult{}, errors.New("private diagnostics"), apperr.KindPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := inputStub{write: func(context.Context, sessionpub.ExecutionRequest) (sessionpub.InputResult, error) {
				return tc.result, tc.err
			}}
			got, err := roundTripClient(t, svc).WriteStdin(t.Context(), operation)
			_ = apperrtest.RequireError(t, err, tc.want, "")
			if got != (sessionpub.InputResult{}) || strings.Contains(err.Error(), "private diagnostics") {
				t.Fatal("failed write_stdin returned evidence or private diagnostics")
			}
		})
	}
}

func TestWorkspaceOperationsWriteStdinRejectsBadRepliesAndDoesNotReplay(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeTarget(operation)
	unknown := []byte{0x50, 1}
	for name, change := range map[string]func(*operationsv1.WriteStdinResponse){
		"empty outcome":   func(r *operationsv1.WriteStdinResponse) { r.Outcome = "" },
		"invalid outcome": func(r *operationsv1.WriteStdinResponse) { r.Outcome = "partial" },
		"other dispatch":  func(r *operationsv1.WriteStdinResponse) { r.Write.Invocation.DispatchId = testOperation().DispatchID },
		"unknown target":  func(r *operationsv1.WriteStdinResponse) { r.GetWrite().ProtoReflect().SetUnknown(unknown) },
		"unknown reply":   func(r *operationsv1.WriteStdinResponse) { r.ProtoReflect().SetUnknown(unknown) },
		"other method": func(r *operationsv1.WriteStdinResponse) {
			addFields(t, r, &operationsv1.InspectExecutionResponse{Inspect: target})
		},
	} {
		t.Run(name, func(t *testing.T) {
			reply := &operationsv1.WriteStdinResponse{Write: proto.CloneOf(target), Outcome: sessionpub.InputOutcomeOK}
			change(reply)
			c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure, operationReply(t, reply))
			if got, err := c.WriteStdin(t.Context(), operation); err == nil || got != (sessionpub.InputResult{}) {
				t.Errorf("worker accepted %s", name)
			}
		})
	}
	t.Run("lost reply does not replay", func(t *testing.T) {
		c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure, func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})
		if got, err := c.WriteStdin(t.Context(), operation); err == nil || got != (sessionpub.InputResult{}) {
			t.Fatal("lost write_stdin reply returned evidence")
		}
	})
	t.Run("redirect does not replay", func(t *testing.T) {
		c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		})
		if got, err := c.WriteStdin(t.Context(), operation); err == nil || got != (sessionpub.InputResult{}) {
			t.Fatal("redirected write_stdin returned evidence")
		}
	})
}
