package clientconnector

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type outputStub struct {
	sessionpub.WorkspaceOperations
	read func(context.Context, sessionpub.ExecutionRequest) (sessionpub.OutputResult, error)
}

func (s outputStub) ReadOutput(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
	return s.read(ctx, req)
}

func TestWorkspaceOperationsReadBoundedOutput(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	for _, tc := range []struct {
		name   string
		output sessionpub.ClientOutput
	}{
		{"full binary range", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Data: bytes.Repeat([]byte{0xff, 0}, 4096), Segments: []workspacepub.OutputSegment{{Stream: workspacepub.StreamStdout, Length: 8000}, {Stream: workspacepub.StreamStderr, Length: 192}}, Offset: 12, NextOffset: 8204, Truncated: true},
		}},
		{"max offset", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Data: bytes.Repeat([]byte{1}, 8192), Segments: stdoutSegment(8192), Offset: math.MaxInt64 - 8192, NextOffset: math.MaxInt64, EOF: true},
		}},
		{"unavailable range", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Offset: 45, NextOffset: 45, Unavailable: true},
		}},
		{"lost range", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Offset: 3, NextOffset: 4, Data: []byte{0x80}, Segments: stdoutSegment(1), Lost: true},
		}},
		{"gap before last byte", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Offset: 11, NextOffset: 12, Data: []byte{1}, Segments: stdoutSegment(1), Lost: true, EOF: true},
		}},
		{"gap before limited range", sessionpub.ClientOutput{
			Stdout: sessionpub.ClientOutputRange{Offset: 13, NextOffset: 14, Data: []byte{2}, Segments: stdoutSegment(1), Lost: true, Truncated: true},
		}},
		{"empty without EOF", sessionpub.ClientOutput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := sessionpub.OutputResult{Execution: sessionpub.ExecutionResult{ExecutionID: operation.ExecutionID, Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32(17))}, Output: tc.output}
			svc := outputStub{read: func(_ context.Context, req sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
				if req != operation {
					t.Error("read target changed")
				}
				return want, nil
			}}
			got, err := roundTripClient(t, svc).ReadOutput(t.Context(), operation)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("read failed to preserve pipe ranges and nonzero exit: %v", err)
			}
		})
	}
}

func TestWorkspaceOperationsRejectInvalidOutputOnBothSides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		output sessionpub.ClientOutput
	}{
		{"negative cursor", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Offset: -1, NextOffset: -1}}},
		{"overflow", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Offset: math.MaxInt64, NextOffset: math.MinInt64, Data: []byte{1}}}},
		{"skipped byte", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{NextOffset: 1}}},
		{"too large", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Data: make([]byte, sessionpub.MaxClientOutputBytes+1), Segments: stdoutSegment(sessionpub.MaxClientOutputBytes + 1), NextOffset: sessionpub.MaxClientOutputBytes + 1}}},
		{"unavailable data", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Data: []byte{1}, Segments: stdoutSegment(1), NextOffset: 1, Unavailable: true}}},
		{"unlabeled data", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Data: []byte{1}, NextOffset: 1}}},
		{"unlabeled tail", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Data: []byte{1, 2}, Segments: stdoutSegment(1), NextOffset: 2}}},
		{"conflicting end", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{EOF: true, Truncated: true}}},
		{"conflicting gaps", sessionpub.ClientOutput{Stdout: sessionpub.ClientOutputRange{Unavailable: true, Lost: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation := testOperation()
			target := encodeTarget(operation)
			result := sessionpub.ExecutionResult{ExecutionID: operation.ExecutionID, Phase: workspacepub.ExecutionPhaseRunning}
			h := handler{operations: outputStub{read: func(context.Context, sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
				return sessionpub.OutputResult{Execution: result, Output: tc.output}, nil
			}}}
			if res, err := h.ReadOutput(t.Context(), &operationsv1.ReadOutputRequest{Read: target}); err == nil || res != nil {
				t.Fatal("connector released invalid evidence")
			}
			reply := &operationsv1.ReadOutputResponse{Read: target, Execution: encodeSummary(operation, result), Output: encodeOutput(tc.output)}
			rejectOutput(t, operation, reply)
		})
	}
}

func stdoutSegment(n int) []workspacepub.OutputSegment {
	return []workspacepub.OutputSegment{{Stream: workspacepub.StreamStdout, Length: n}}
}

func rejectOutput(t *testing.T, operation sessionpub.ExecutionRequest, reply proto.Message) {
	t.Helper()
	c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceReadOutputProcedure, operationReply(t, reply))
	if got, err := c.ReadOutput(t.Context(), operation); err == nil || !reflect.DeepEqual(got, sessionpub.OutputResult{}) {
		t.Fatal("unbound or incomplete pipe data reached the worker")
	}
}

func TestWorkspaceOperationsRejectCallerOutputOffset(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeTarget(operation)
	raw, err := protojson.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"read":` + string(raw) + `,"offset":1}`)
	secret := config.NewSecret(rand.Text() + rand.Text())
	router := operationRouter(t, secret, outputStub{read: func(context.Context, sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
		t.Error("JSON decoder discarded a caller-supplied offset")
		return sessionpub.OutputResult{}, nil
	}})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(httpkit.HeaderContentType, "application/json")
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		router.ServeHTTP(w, r)
	}))
	if got, err := operationClient(t, srv, secret).ReadOutput(t.Context(), operation); err == nil || !reflect.DeepEqual(got, sessionpub.OutputResult{}) {
		t.Fatal("caller-supplied offset returned evidence")
	}
}

func TestWorkspaceOperationsRejectUnboundOutputReplies(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeTarget(operation)
	unknown := []byte{0x50, 1}
	for name, change := range map[string]func(*operationsv1.ReadOutputResponse){
		"oversized response": func(r *operationsv1.ReadOutputResponse) {
			r.GetExecution().ProtoReflect().SetUnknown(bytes.Repeat([]byte{0x20, 0}, 1<<20))
		},
		"missing stdout":  func(r *operationsv1.ReadOutputResponse) { r.Output.Stdout = nil },
		"other execution": func(r *operationsv1.ReadOutputResponse) { r.Read.ExecutionId = testOperation().ExecutionID.String() },
		"missing output":  func(r *operationsv1.ReadOutputResponse) { r.Output = nil },
		"missing summary": func(r *operationsv1.ReadOutputResponse) { r.Execution = nil },
		"missing target":  func(r *operationsv1.ReadOutputResponse) { r.Read = nil },
		"unknown summary": func(r *operationsv1.ReadOutputResponse) { r.GetExecution().ProtoReflect().SetUnknown(unknown) },
		"other operation": func(r *operationsv1.ReadOutputResponse) {
			addFields(t, r, &operationsv1.InspectExecutionResponse{Inspect: target})
		},
		"unknown response": func(r *operationsv1.ReadOutputResponse) { r.ProtoReflect().SetUnknown(unknown) },
		"unknown target":   func(r *operationsv1.ReadOutputResponse) { r.GetRead().ProtoReflect().SetUnknown(unknown) },
		"unknown output":   func(r *operationsv1.ReadOutputResponse) { r.GetOutput().ProtoReflect().SetUnknown(unknown) },
		"unknown stdout": func(r *operationsv1.ReadOutputResponse) {
			r.GetOutput().GetStdout().ProtoReflect().SetUnknown(unknown)
		},
	} {
		t.Run(name, func(t *testing.T) {
			reply := &operationsv1.ReadOutputResponse{
				Read: proto.CloneOf(target), Execution: &operationsv1.ExecutionSummary{Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING},
				Output: &operationsv1.ClientOutput{Stdout: &operationsv1.ClientOutputRange{Data: []byte{1}, Segments: []*workspacev1.OutputSegment{{Stream: workspacev1.OutputStream_OUTPUT_STREAM_STDOUT, Length: 1}}, NextOffset: 1}},
			}
			change(reply)
			rejectOutput(t, operation, reply)
		})
	}
	summary := &operationsv1.ExecutionSummary{Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING}
	rejectOutput(t, operation, &operationsv1.InspectExecutionResponse{Inspect: target, Execution: summary})
	inspect := &operationsv1.InspectExecutionResponse{Inspect: target, Execution: summary}
	addFields(t, inspect, &operationsv1.ReadOutputResponse{Output: &operationsv1.ClientOutput{Stdout: &operationsv1.ClientOutputRange{Data: []byte{1}, Segments: []*workspacev1.OutputSegment{{Stream: workspacev1.OutputStream_OUTPUT_STREAM_STDOUT, Length: 1}}, NextOffset: 1}}})
	c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure, operationReply(t, inspect))
	if got, err := c.InspectExecution(t.Context(), operation); err == nil || got != (sessionpub.ExecutionResult{}) {
		t.Fatal("inspection returned output")
	}
}
