package rpckit_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/otelconnect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestInternalRPCDoubleInterceptor500ReportsExactlyOnce(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "InternalDedupeService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "Fail500",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
			},
		},
	})
	const prefix = "/testrpc.v1.InternalDedupeService/"

	otelIC, err := rpckit.NewOTelInterceptor(true, otelconnect.WithTracerProvider(prov.TracerProvider), otelconnect.WithMeterProvider(prov.MeterProvider))
	if err != nil {
		t.Fatalf("NewOTelInterceptor failed: %v", err)
	}
	secret := config.NewSecret("internal-test-secret-1234")
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.SetOTelInterceptor(otelIC)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(secret))

	router := httpkit.NewRouter()
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"Fail500", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return nil, apperr.Wrap(errors.New("pg primary down"), apperr.KindInternal, "iam.db_down", "database unavailable")
		})
	})

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, 0)
	srv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(router, logger))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)
	callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	callCtx, info := connect.NewClientContext(callCtx)
	info.RequestHeader().Set("X-Memoh-Internal-Token", secret.ExposeSecret())

	_, callErr := callUnaryString(callCtx, cli, prefix+"Fail500", "ping")
	if connect.CodeOf(callErr) != connect.CodeInternal {
		t.Fatalf("code = %v, want internal (%v)", connect.CodeOf(callErr), callErr)
	}
	for _, wantField := range []string{
		`"rpc_procedure":"` + prefix + `Fail500"`,
		`"rpc_plane":"PLANE_INTERNAL"`,
		`"plane":"internal"`,
		`"credential_kind":"internal_token"`,
	} {
		if !strings.Contains(logBuf.String(), wantField) {
			t.Fatalf("expected %s in internal WideEvent log, got: %s", wantField, logBuf.String())
		}
	}

	events := sink.Events()
	if len(events) != 1 {
		t.Fatalf("captured Sentry events on :19090 500 = %d, want EXACTLY 1 (got %+v)", len(events), events)
	}
	if events[0].Mechanism != "memoh.apperr" || !strings.Contains(events[0].Message, "pg primary down") {
		t.Fatalf("unexpected event payload: %+v", events[0])
	}
	if events[0].TraceID == "" {
		t.Fatal("expected trace_id correlation on :19090 500 Sentry event")
	}
}

func TestRecoveryInterceptorUnaryStreamingAndAbortPassthrough(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "PanicService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "UnaryPanic",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
			{
				Name:            "StreamMidPanic",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				ServerStreaming: true,
			},
			{
				Name: "UnaryAbort",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
		},
	})
	const prefix = "/testrpc.v1.PanicService/"

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"UnaryPanic", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			panic("unary kaboom")
		})
		registerServerStreamString(srv, prefix+"StreamMidPanic", func(_ context.Context, _ *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			if sendErr := send(wrapperspb.String("first-frame")); sendErr != nil {
				return sendErr
			}
			panic("stream mid kaboom")
		})
		registerUnaryString(srv, prefix+"UnaryAbort", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			panic(http.ErrAbortHandler)
		})
	})

	srv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(router, nil))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)

	// 1. Unary panic returns sanitized internal *connect.Error + 1 Sentry panic event.
	_, uErr := callUnaryString(t.Context(), cli, prefix+"UnaryPanic", "go")
	if connect.CodeOf(uErr) != connect.CodeInternal {
		t.Fatalf("UnaryPanic code = %v, want internal", connect.CodeOf(uErr))
	}
	if strings.Contains(uErr.Error(), "unary kaboom") {
		t.Fatalf("UnaryPanic leaked panic string to client: %v", uErr)
	}
	ed, ok := rpckit.ExtractErrorDetail(uErr)
	if !ok || ed.GetCode() != apperr.CodeInternalError {
		t.Fatalf("expected ErrorDetail on recovered unary panic, got ok=%v ed=%+v", ok, ed)
	}

	// 2. Streaming mid-stream panic receives first frame, then sanitized EndStreamResponse internal error + 1 Sentry panic event.
	gotItems, streamEndErr := callServerStreamString(t.Context(), cli, prefix+"StreamMidPanic", "go")
	if len(gotItems) != 1 || gotItems[0] != "first-frame" {
		t.Fatalf("expected [first-frame] before panic, got %v", gotItems)
	}
	if connect.CodeOf(streamEndErr) != connect.CodeInternal {
		t.Fatalf("StreamMidPanic end error code = %v, want internal (%v)", connect.CodeOf(streamEndErr), streamEndErr)
	}

	// 3. Verify http.ErrAbortHandler re-panics cleanly through NewRecoveryInterceptor.
	var abortRec any
	func() {
		defer func() { abortRec = recover() }()
		ic := rpckit.NewRecoveryInterceptor()
		wrapped := ic(func(context.Context, connect.Spec, connect.ServerStream) error {
			panic(http.ErrAbortHandler)
		})
		_ = wrapped(t.Context(), connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: prefix + "UnaryAbort"}, nil)
	}()
	if !httpkit.IsAbortHandlerPanic(abortRec) {
		t.Fatalf("expected http.ErrAbortHandler passthrough, got %v", abortRec)
	}

	events := sink.Events()
	if len(events) != 2 {
		t.Fatalf("captured Sentry events = %d, want 2 (1 unary panic + 1 stream panic)", len(events))
	}
	for i, ev := range events {
		if ev.Level != "fatal" || ev.Mechanism != "memoh.panic" || ev.Handled {
			t.Fatalf("event[%d] unexpected: %+v", i, ev)
		}
	}

	// 4. Verify enrichConnectError passes ce.Unwrap() to RecordErrorTelemetry.
	wrappedCause := errors.New("raw connect inner cause")
	_ = rpckit.ToConnectError(t.Context(), connect.NewError(connect.CodeInternal, "internal failure").WithCause(wrappedCause))
	eventsAfter := sink.Events()
	if len(eventsAfter) != 3 || !strings.Contains(eventsAfter[2].Message, "raw connect inner cause") {
		t.Fatalf("expected enrichConnectError to preserve ce.Unwrap(), got %+v", eventsAfter)
	}
}
