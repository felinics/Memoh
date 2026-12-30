package clientconnector

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type executionStub struct {
	sessionpub.WorkspaceOperations
	start, inspect, stop func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error)
}

func (s executionStub) StartExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.start(ctx, req)
}

func (s executionStub) InspectExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.inspect(ctx, req)
}

func (s executionStub) StopExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	return s.stop(ctx, req)
}

func testOperation() sessionpub.ExecutionRequest {
	return sessionpub.ExecutionRequest{
		TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: workspacepub.NewWorkspaceID(),
		InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
		ExecutionID: workspacepub.NewExecutionID(),
	}
}

func operationRouter(t *testing.T, secret config.Secret, svc sessionpub.WorkspaceOperations) http.Handler {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(secret))
	router := httpkit.NewRouter()
	Mount(reg, router, svc, nil)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatal(err)
	}
	return httpkit.InternalEdgeMiddleware(router, nil)
}

func operationClient(t *testing.T, srv *httptest.Server, secret config.Secret) sessionpub.WorkspaceOperations {
	t.Helper()
	memory, ok := srv.Client().Transport.(*http.Transport)
	if !ok || memory == nil {
		t.Fatal("unexpected test transport")
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return NewClient(srv.URL, secret, &http.Transport{Protocols: protocols, DisableKeepAlives: true, DialContext: memory.DialContext})
}

func roundTripClient(t *testing.T, svc sessionpub.WorkspaceOperations) sessionpub.WorkspaceOperations {
	t.Helper()
	secret := config.NewSecret(rand.Text() + rand.Text())
	return operationClient(t, httptest.NewTestServer(t, operationRouter(t, secret, svc)), secret)
}

func TestWorkspaceOperationsWireEnums(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeTarget(operation)
	if got, ok := decodeTarget(target); !ok || got != operation {
		t.Fatal("dispatch identity changed")
	}
	for _, raw := range []string{`{"operation":"restart"}`, `{"operation":"stop_execution"}`, `{"operation":0}`, `{"operation":255}`} {
		if err := protojson.Unmarshal([]byte(raw), new(operationsv1.ExecutionTarget)); err == nil {
			t.Fatalf("accepted operation alias: %s", raw)
		}
	}
	if err := protojson.Unmarshal([]byte(`{"phase":"lost"}`), new(operationsv1.ExecutionSummary)); err == nil {
		t.Fatal("accepted lost as an execution phase")
	}
	for phase, wire := range map[workspacepub.ExecutionPhase]workspacev1.ExecutionPhase{
		workspacepub.ExecutionPhaseRegistered:       workspacev1.ExecutionPhase_EXECUTION_PHASE_REGISTERED,
		workspacepub.ExecutionPhaseStartUnconfirmed: workspacev1.ExecutionPhase_EXECUTION_PHASE_START_UNCONFIRMED,
		workspacepub.ExecutionPhaseRunning:          workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING,
		workspacepub.ExecutionPhaseFinished:         workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED,
		workspacepub.ExecutionPhaseOutcomeUnknown:   workspacev1.ExecutionPhase_EXECUTION_PHASE_OUTCOME_UNKNOWN,
	} {
		want := sessionpub.ExecutionResult{ExecutionID: operation.ExecutionID, Phase: phase}
		h := handler{operations: executionStub{inspect: func(_ context.Context, got sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
			if got != operation {
				t.Fatal("inspection target changed")
			}
			return want, nil
		}}}
		reply, err := h.InspectExecution(t.Context(), &operationsv1.InspectExecutionRequest{Inspect: target})
		if err != nil || reply.GetExecution().GetPhase() != wire || !proto.Equal(reply.GetInspect(), target) {
			t.Fatalf("wrong wire phase for %s: %v", phase, err)
		}
		got, err := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure, operationReply(t, reply)).InspectExecution(t.Context(), operation)
		if err != nil || got != want {
			t.Fatalf("summary changed for %s: %v", phase, err)
		}
	}
}

func TestWorkspaceOperationsRejectInvalidDispatchOnBothSides(t *testing.T) {
	t.Parallel()
	secret := config.NewSecret(rand.Text() + rand.Text())
	var delivered, requests atomic.Int32
	router := operationRouter(t, secret, executionStub{start: func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
		delivered.Add(1)
		return sessionpub.ExecutionResult{}, errors.New("not authorized")
	}})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		router.ServeHTTP(w, r)
	}))
	client := operationClient(t, srv, secret)
	e := testOperation()
	for _, change := range []func(*sessionpub.ExecutionRequest){
		func(e *sessionpub.ExecutionRequest) { e.TenantID = uuid.Nil() },
		func(e *sessionpub.ExecutionRequest) { e.SessionID = sessionpub.SessionID{} },
		func(e *sessionpub.ExecutionRequest) { e.InstanceID = "provider-call-id" },
		func(e *sessionpub.ExecutionRequest) { e.DispatchID = uuid.NewV4().String() },
		func(e *sessionpub.ExecutionRequest) { e.ExecutionID = workspacepub.ExecutionID{} },
		func(e *sessionpub.ExecutionRequest) { e.WorkspaceID = workspacepub.WorkspaceID{} },
		func(e *sessionpub.ExecutionRequest) { e.WorkerFence = "" },
		func(e *sessionpub.ExecutionRequest) { e.WorkerFence = uuid.NewV4().String() },
		func(e *sessionpub.ExecutionRequest) { e.WorkerFence = strings.Repeat("A", 64) },
	} {
		bad := e
		change(&bad)
		if result, err := client.StartExecution(t.Context(), bad); err == nil || result != (sessionpub.ExecutionResult{}) {
			t.Fatal("invalid local dispatch returned evidence")
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid dispatch reached the network")
	}
	rpcCfg := rpckit.DefaultClientConfig(srv.URL)
	rpcCfg.SharedSecret = secret
	rpc := operationsv1connect.NewWorkspaceOperationsServiceClient(rpckit.NewClientWithInterceptors(srv.Client(), srv.URL,
		[]connect.ClientInterceptor{rpckit.NewClientInterceptor(rpcCfg)}))
	for _, change := range []func(*operationsv1.ExecutionTarget){
		func(t *operationsv1.ExecutionTarget) { t.Invocation.Binding.TenantId = e.TenantID.String() },
		func(t *operationsv1.ExecutionTarget) {
			t.Invocation.Binding.SessionId = t.GetInvocation().GetBinding().GetWorkspaceId()
		},
		func(t *operationsv1.ExecutionTarget) { t.Invocation.DispatchId = "" },
		func(t *operationsv1.ExecutionTarget) {
			t.Invocation.InstanceId = " " + t.GetInvocation().GetInstanceId()
		},
		func(t *operationsv1.ExecutionTarget) { t.ExecutionId = "exec_" + strings.Repeat("0", 26) },
		func(t *operationsv1.ExecutionTarget) { t.ExecutionId = t.GetInvocation().GetBinding().GetWorkspaceId() },
		func(t *operationsv1.ExecutionTarget) { t.ExecutionId = e.ExecutionID.UUID().String() },
		func(t *operationsv1.ExecutionTarget) { t.Invocation.Binding.WorkspaceId = t.GetExecutionId() },
		func(t *operationsv1.ExecutionTarget) { t.Invocation.Binding.WorkspaceId = "" },
		func(t *operationsv1.ExecutionTarget) { t.Invocation.Binding.WorkerFence = "" },
		func(t *operationsv1.ExecutionTarget) { t.Invocation.Binding.WorkerFence = strings.Repeat("g", 64) },
		func(t *operationsv1.ExecutionTarget) {
			t.GetInvocation().GetBinding().ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
		func(t *operationsv1.ExecutionTarget) { t.GetInvocation().ProtoReflect().SetUnknown([]byte{0x50, 1}) },
		func(t *operationsv1.ExecutionTarget) { t.ProtoReflect().SetUnknown([]byte{0x38, 0}) },
		func(t *operationsv1.ExecutionTarget) { t.ProtoReflect().SetUnknown([]byte{0x38, 77}) },
		func(t *operationsv1.ExecutionTarget) { t.ProtoReflect().SetUnknown([]byte{0x38, 0x84, 2}) },
		func(t *operationsv1.ExecutionTarget) { t.ProtoReflect().SetUnknown([]byte{0x4a, 1, 'x'}) },
		func(t *operationsv1.ExecutionTarget) { t.Invocation = nil },
	} {
		target := encodeTarget(e)
		change(target)
		if _, err := rpc.StartExecution(t.Context(), &operationsv1.StartExecutionRequest{Start: target}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("invalid remote dispatch: %v", err)
		}
	}
	target := encodeTarget(e)
	req := &operationsv1.ReadOutputRequest{Read: target}
	req.ProtoReflect().SetUnknown([]byte{0x10, 1})
	if _, err := rpc.ReadOutput(t.Context(), req); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unexpected request field: %v", err)
	}
	target.Invocation.InstanceId = strings.Repeat("x", 4096)
	if _, err := rpc.ReadOutput(t.Context(), &operationsv1.ReadOutputRequest{Read: target}); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("oversized request: %v", err)
	}
	if delivered.Load() != 0 {
		t.Fatal("invalid target reached the workspace")
	}
}

func TestWorkspaceOperationsPreserveOnlyBoundEvidence(t *testing.T) {
	t.Parallel()
	testOperationEvidence(t, false)
}

func TestWorkspaceOperationsStopOriginalExecution(t *testing.T) {
	t.Parallel()
	t.Run("summary", func(t *testing.T) { testOperationEvidence(t, true) })
	t.Run("delivery", func(t *testing.T) { testOperationDelivery(t, true) })
	for _, tc := range []struct {
		name string
		err  error
		want apperr.Kind
	}{
		{"denied", apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "private diagnostics"), apperr.KindPermissionDenied},
		{"invalid dispatch", invalidRequest(), apperr.KindPermissionDenied},
		{"unavailable", unavailable(), apperr.KindPrecondition},
		{"lost downstream reply", errors.New("private diagnostics"), apperr.KindPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := roundTripOperation(t, true, testOperation(), sessionpub.ExecutionResult{}, tc.err)
			_ = apperrtest.RequireError(t, err, tc.want, "")
			if got != (sessionpub.ExecutionResult{}) || strings.Contains(err.Error(), "private diagnostics") {
				t.Fatal("failed stop returned evidence or private diagnostics")
			}
		})
	}
}

func roundTripOperation(t *testing.T, stop bool, operation sessionpub.ExecutionRequest, result sessionpub.ExecutionResult, serviceErr error) (sessionpub.ExecutionResult, error) {
	t.Helper()
	serve := func(_ context.Context, got sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
		if got != operation {
			t.Error("dispatch identity changed")
		}
		return result, serviceErr
	}
	if stop {
		return roundTripClient(t, executionStub{stop: serve}).StopExecution(t.Context(), operation)
	}
	return roundTripClient(t, executionStub{start: serve}).StartExecution(t.Context(), operation)
}

func testOperationEvidence(t *testing.T, stop bool) {
	t.Helper()
	operation := testOperation()
	for _, tc := range []struct {
		name   string
		result sessionpub.ExecutionResult
		err    error
		valid  bool
	}{
		{"registered", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseRegistered}, nil, true},
		{"running", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseRunning}, nil, true},
		{"unknown", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseOutcomeUnknown}, nil, true},
		{"not started", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished}, nil, true},
		{"exit zero", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32)}, nil, true},
		{"already exited", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32(17))}, nil, true},
		{"terminated", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32(143)), Signal: "SIGTERM"}, nil, true},
		{"missing phase", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseUnspecified}, nil, false},
		{"invalid phase", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhase(255)}, nil, false},
		{"signal with success", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32), Signal: "SIGTERM"}, nil, false},
		{"exit without outcome", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseOutcomeUnknown, ExitCode: new(int32)}, nil, false},
		{"early signal", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseRunning, Signal: "SIGTERM"}, nil, false},
		{"free text", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, Signal: "private diagnostics"}, nil, false},
		{"other execution", sessionpub.ExecutionResult{ExecutionID: testOperation().ExecutionID, Phase: workspacepub.ExecutionPhaseFinished}, nil, false},
		{"partial result", sessionpub.ExecutionResult{Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32)}, errors.New("private diagnostics"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.result.ExecutionID.IsZero() {
				tc.result.ExecutionID = operation.ExecutionID
			}
			got, err := roundTripOperation(t, stop, operation, tc.result, tc.err)
			switch {
			case tc.valid:
				if err != nil || !reflect.DeepEqual(got, tc.result) {
					t.Fatalf("unexpected result: %+v, %v", got, err)
				}
			case err == nil || got != (sessionpub.ExecutionResult{}) || strings.Contains(err.Error(), "private diagnostics"):
				t.Fatal("invalid result or private diagnostics escaped")
			case stop:
				_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
			default:
				_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, "agentcore.workspace_operation_unavailable")
			}
		})
	}
}

func TestWorkspaceOperationsDoNotRedirectReplayOrRetarget(t *testing.T) {
	t.Parallel()
	testOperationDelivery(t, false)
}

func operationReply(t *testing.T, reply proto.Message) http.HandlerFunc {
	t.Helper()
	data, err := proto.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(httpkit.HeaderContentType, "application/proto")
		_, _ = w.Write(data)
	}
}

func deliverOnce(t *testing.T, procedure string, respond http.HandlerFunc) sessionpub.WorkspaceOperations {
	t.Helper()
	var attempts atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) != 1 || r.URL.Path != procedure {
			t.Error("request repeated, redirected or sent to a different method")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		respond(w, r)
	}))
	t.Cleanup(func() {
		if n := attempts.Load(); n != 1 {
			t.Errorf("expected one delivery, got %d", n)
		}
	})
	return operationClient(t, srv, config.NewSecret(rand.Text()+rand.Text()))
}

func testOperationDelivery(t *testing.T, stop bool) {
	t.Helper()
	operation := testOperation()
	target := encodeTarget(operation)
	base := &operationsv1.ExecutionSummary{Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED, ExitCode: new(int32)}
	reply := func(target *operationsv1.ExecutionTarget, summary *operationsv1.ExecutionSummary) proto.Message {
		if stop {
			return &operationsv1.StopExecutionResponse{Stop: target, Execution: summary}
		}
		return &operationsv1.StartExecutionResponse{Start: target, Execution: summary}
	}
	deliver := func(t *testing.T, respond http.HandlerFunc) (sessionpub.ExecutionResult, error) {
		t.Helper()
		if stop {
			return deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceStopExecutionProcedure, respond).StopExecution(t.Context(), operation)
		}
		return deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceStartExecutionProcedure, respond).StartExecution(t.Context(), operation)
	}
	t.Run("exact reply", func(t *testing.T) {
		got, err := deliver(t, operationReply(t, reply(target, base)))
		want := sessionpub.ExecutionResult{ExecutionID: operation.ExecutionID, Phase: workspacepub.ExecutionPhaseFinished, ExitCode: new(int32)}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("exact reply failed: %+v, %v", got, err)
		}
	})
	reject := func(t *testing.T, respond http.HandlerFunc, lost bool) {
		t.Helper()
		got, err := deliver(t, respond)
		if err == nil || got != (sessionpub.ExecutionResult{}) {
			t.Fatalf("unexpected result: %+v, %v", got, err)
		}
		if stop && !lost {
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, "agentcore.workspace_operation_unavailable")
		}
	}
	t.Run("redirect", func(t *testing.T) {
		reject(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		}, false)
	})
	t.Run("lost reply", func(t *testing.T) {
		reject(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true)
	})
	for name, interrupted := range map[string]bool{"interrupted body": true, "malformed body": false} {
		t.Run(name, func(t *testing.T) {
			reject(t, func(w http.ResponseWriter, r *http.Request) {
				// Finish the upload before closing the single-use connection.
				// Only the response length should distinguish these two cases.
				if _, readErr := io.Copy(io.Discard, r.Body); readErr != nil {
					t.Errorf("read operation request: %v", readErr)
					return
				}
				w.Header().Set(httpkit.HeaderContentType, "application/proto")
				if interrupted {
					w.Header().Set("Content-Length", "2")
				} else {
					w.Header().Set("Content-Length", "1")
				}
				_, _ = w.Write([]byte{0x0a})
			}, interrupted)
		})
	}
	other := encodeTarget(testOperation())
	for name, change := range map[string]func(*operationsv1.ExecutionTarget){
		"other tenant": func(r *operationsv1.ExecutionTarget) {
			r.Invocation.Binding.TenantId = other.GetInvocation().GetBinding().GetTenantId()
		},
		"other session": func(r *operationsv1.ExecutionTarget) {
			r.Invocation.Binding.SessionId = other.GetInvocation().GetBinding().GetSessionId()
		},
		"other workspace": func(r *operationsv1.ExecutionTarget) {
			r.Invocation.Binding.WorkspaceId = other.GetInvocation().GetBinding().GetWorkspaceId()
		},
		"other execution": func(r *operationsv1.ExecutionTarget) { r.ExecutionId = other.GetExecutionId() },
		"other instance":  func(r *operationsv1.ExecutionTarget) { r.Invocation.InstanceId = other.GetInvocation().GetInstanceId() },
		"other dispatch":  func(r *operationsv1.ExecutionTarget) { r.Invocation.DispatchId = other.GetInvocation().GetDispatchId() },
		"other worker":    func(r *operationsv1.ExecutionTarget) { r.Invocation.Binding.WorkerFence = strings.Repeat("b", 64) },
		"unknown binding": func(r *operationsv1.ExecutionTarget) {
			r.GetInvocation().GetBinding().ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			altered := proto.CloneOf(target)
			change(altered)
			reject(t, operationReply(t, reply(altered, base)), false)
		})
	}
	type response = operationsv1.ExecutionSummary
	for name, change := range map[string]func(*response){
		"missing phase":       func(r *response) { r.Phase, r.ExitCode = workspacev1.ExecutionPhase_EXECUTION_PHASE_UNSPECIFIED, nil },
		"unknown phase":       func(r *response) { r.Phase = 99 },
		"wide phase":          func(r *response) { r.Phase = workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED + 256 },
		"false exit":          func(r *response) { r.Phase = workspacev1.ExecutionPhase_EXECUTION_PHASE_OUTCOME_UNKNOWN },
		"untrusted signal":    func(r *response) { r.Signal, r.ExitCode = "private diagnostics", nil },
		"signal with success": func(r *response) { r.Signal = "SIGTERM" },
		"unknown summary":     func(r *response) { r.ProtoReflect().SetUnknown([]byte{0x50, 1}) },
	} {
		t.Run(name, func(t *testing.T) {
			altered := proto.CloneOf(base)
			change(altered)
			reject(t, operationReply(t, reply(target, altered)), false)
		})
	}
	reject(t, operationReply(t, &operationsv1.InspectExecutionResponse{Inspect: target, Execution: base}), false)
	for _, output := range []*operationsv1.ClientOutput{{}, {Stdout: &operationsv1.ClientOutputRange{}}} {
		mixed := reply(target, base)
		addFields(t, mixed, &operationsv1.ReadOutputResponse{Output: output})
		reject(t, operationReply(t, mixed), false)
	}
}

// Inject actual fields of another method, not just an arbitrary unknown byte.
func addFields(t *testing.T, dst, extra proto.Message) {
	t.Helper()
	raw, err := proto.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	dst.ProtoReflect().SetUnknown(raw)
}

func TestWorkspaceOperationsClientDeadlines(t *testing.T) {
	t.Parallel()
	tr := new(http.Transport)
	hc := newHTTPClient(tr)
	if hc.Timeout != 0 || hc.Transport != tr || !errors.Is(hc.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatalf("unexpected HTTP client settings: timeout=%v transport=%p", hc.Timeout, hc.Transport)
	}

	operation := testOperation()
	secret := config.NewSecret(rand.Text() + rand.Text())
	var headerTimeoutMS atomic.Int64
	var handlerRemaining atomic.Int64
	var release atomic.Pointer[chan struct{}]
	router := operationRouter(t, secret, executionStub{inspect: func(ctx context.Context, _ sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
		if deadline, ok := ctx.Deadline(); ok {
			handlerRemaining.Store(int64(time.Until(deadline)))
		} else {
			handlerRemaining.Store(-1)
		}
		return sessionpub.ExecutionResult{ExecutionID: operation.ExecutionID, Phase: workspacepub.ExecutionPhaseRunning}, nil
	}})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ms, err := strconv.ParseInt(r.Header.Get("Connect-Timeout-Ms"), 10, 64); err == nil {
			headerTimeoutMS.Store(ms)
		} else {
			headerTimeoutMS.Store(-1)
		}
		if done := release.Load(); done != nil {
			select {
			case <-r.Context().Done():
			case <-*done:
			}
			return
		}
		router.ServeHTTP(w, r)
	}))
	c := operationClient(t, srv, secret)

	t.Run("default deadline without caller deadline", func(t *testing.T) {
		headerTimeoutMS.Store(0)
		handlerRemaining.Store(0)
		if _, err := c.InspectExecution(t.Context(), operation); err != nil {
			t.Fatalf("inspect failed: %v", err)
		}
		if ms := headerTimeoutMS.Load(); ms <= 15000 || ms > defaultCallTimeout.Milliseconds() {
			t.Fatalf("Connect-Timeout-Ms = %d, want (15000, %d]", ms, defaultCallTimeout.Milliseconds())
		}
		if rem := time.Duration(handlerRemaining.Load()); rem <= 15*time.Second || rem > defaultCallTimeout {
			t.Fatalf("handler remaining deadline = %v, want (15s, %v]", rem, defaultCallTimeout)
		}
	})

	t.Run("longer caller deadline preserved", func(t *testing.T) {
		headerTimeoutMS.Store(0)
		handlerRemaining.Store(0)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		if _, err := c.InspectExecution(ctx, operation); err != nil {
			t.Fatalf("inspect failed: %v", err)
		}
		if ms := headerTimeoutMS.Load(); ms <= 45000 || ms > 60000 {
			t.Fatalf("Connect-Timeout-Ms = %d, want (45000, 60000]", ms)
		}
		if rem := time.Duration(handlerRemaining.Load()); rem <= 45*time.Second || rem > 60*time.Second {
			t.Fatalf("handler remaining deadline = %v, want (45s, 60s]", rem)
		}
	})

	t.Run("shorter caller deadline header propagated", func(t *testing.T) {
		headerTimeoutMS.Store(0)
		handlerRemaining.Store(0)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := c.InspectExecution(ctx, operation); err != nil {
			t.Fatalf("inspect failed: %v", err)
		}
		if ms := headerTimeoutMS.Load(); ms <= 0 || ms > 2000 {
			t.Fatalf("Connect-Timeout-Ms = %d, want (0, 2000]", ms)
		}
		if rem := time.Duration(handlerRemaining.Load()); rem <= 0 || rem > 2*time.Second {
			t.Fatalf("handler remaining deadline = %v, want (0, 2s]", rem)
		}
	})

	t.Run("shorter caller deadline cancels request", func(t *testing.T) {
		done := make(chan struct{})
		release.Store(&done)
		defer func() {
			release.Store(nil)
			close(done)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.InspectExecution(ctx, operation)
		elapsed := time.Since(start)
		if err == nil || (!errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) && connect.CodeOf(err) != connect.CodeDeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got err=%v ctxErr=%v code=%v", err, ctx.Err(), connect.CodeOf(err))
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("call ignored short deadline: elapsed %v", elapsed)
		}
	})
}
