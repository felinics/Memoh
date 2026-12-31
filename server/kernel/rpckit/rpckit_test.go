package rpckit_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"
	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type failingReceiveStream struct {
	err error
}

type stubCaptchaVerifier struct {
	calls []rpckit.CaptchaVerifyInput
	err   error
}

type captchaStageVerifier struct {
	onVerify func()
}

type stubRPCSessionAuth struct {
	tokens      map[string]authctx.AuthContext
	recordCalls int
	cookies     []*http.Cookie
	renewed     bool
}

func (f failingReceiveStream) Receive(any) error { return f.err }
func (f failingReceiveStream) SendHeaders() error {
	return nil
}
func (f failingReceiveStream) Send(any) error { return nil }

func (s *stubCaptchaVerifier) VerifyRequest(_ context.Context, in rpckit.CaptchaVerifyInput) error {
	s.calls = append(s.calls, in)
	return s.err
}

func registerUnaryString(
	srv *connect.Server,
	proc string,
	fn func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error),
) {
	srv.Register(connect.Method{
		Spec: connect.Spec{
			StreamType: connect.StreamTypeUnary,
			Procedure:  proc,
		},
		Handler: func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
			var req wrapperspb.StringValue
			if err := stream.Receive(&req); err != nil {
				return err
			}
			res, err := fn(ctx, &req)
			if err != nil {
				return err
			}
			return stream.Send(res)
		},
	})
}

func registerServerStreamString(
	srv *connect.Server,
	proc string,
	fn func(context.Context, *wrapperspb.StringValue, func(*wrapperspb.StringValue) error) error,
) {
	srv.Register(connect.Method{
		Spec: connect.Spec{
			StreamType: connect.StreamTypeServer,
			Procedure:  proc,
		},
		Handler: func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
			var req wrapperspb.StringValue
			if err := stream.Receive(&req); err != nil {
				return err
			}
			return fn(ctx, &req, func(msg *wrapperspb.StringValue) error {
				return stream.Send(msg)
			})
		},
	})
}

func callUnaryString(ctx context.Context, cli *connect.Client, proc, val string) (*wrapperspb.StringValue, error) {
	var res wrapperspb.StringValue
	err := cli.CallUnary(
		ctx,
		connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: proc},
		wrapperspb.String(val),
		&res,
	)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func callServerStreamString(ctx context.Context, cli *connect.Client, proc, val string) ([]string, error) {
	st, err := cli.CallServerStream(
		ctx,
		connect.Spec{StreamType: connect.StreamTypeServer, Procedure: proc},
		wrapperspb.String(val),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var out []string
	for {
		var msg wrapperspb.StringValue
		if recvErr := st.Receive(&msg); recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return out, nil
			}
			return out, recvErr
		}
		out = append(out, msg.GetValue())
	}
}

func TestNewRegistrarPanicsOnUnspecifiedPlane(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected NewRegistrar(PLANE_UNSPECIFIED) to panic")
		}
	}()
	_ = rpckit.NewRegistrar(commonv1.Plane_PLANE_UNSPECIFIED)
}

func TestCompleteMediationUnaryAndStreamingErrorDetailAndOTel(t *testing.T) {
	t.Parallel()

	const (
		permCustomerRead   authctx.Permission = "resource:read"
		permCustomerDelete authctx.Permission = "resource:delete"
		permAccountRead    authctx.Permission = "iam:self:read"
	)

	custSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "EchoService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "PublicPing",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
			{
				Name:            "PublicStream",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				ServerStreaming: true,
			},
			{
				Name: "AccountSessionOnly",
				Auth: &commonv1.MethodAuthRule{
					Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
				},
			},
			{
				Name: "AccountMachineRead",
				Auth: &commonv1.MethodAuthRule{
					Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope:        commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
					AllowMachine: true,
					Permission:   string(permAccountRead),
				},
			},
			{
				Name: "CustomerEcho",
				Auth: &commonv1.MethodAuthRule{
					Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
					AllowMachine: true,
					Permission:   string(permCustomerRead),
				},
			},
			{
				Name: "CustomerHumanTenantDelete",
				Auth: &commonv1.MethodAuthRule{
					Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope:      commonv1.AuthScope_AUTH_SCOPE_TENANT,
					Permission: string(permCustomerDelete),
				},
			},
			{
				Name:            "CustomerStream",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, AllowMachine: true, Permission: string(permCustomerRead)},
				ServerStreaming: true,
			},
		},
	})

	staffSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "AdminEchoService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "StaffPublicLogin",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
			{
				Name: "StaffSessionOnly",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
			},
			{
				Name: "StaffInspect",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: string(authctx.StaffReadOnly)},
			},
			{
				Name: "StaffMutate",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: string(authctx.StaffWrite)},
			},
			{
				Name:            "StaffStream",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: string(authctx.StaffReadOnly)},
				ServerStreaming: true,
			},
		},
	})

	prov := telemetrytest.NewProviders(t)

	otelInt, err := rpckit.NewOTelInterceptor(
		false,
		otelconnect.WithTracerProvider(prov.TracerProvider),
		otelconnect.WithPropagator(propagation.TraceContext{}),
	)
	if err != nil {
		t.Fatalf("NewOTelInterceptor: %v", err)
	}

	custReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	custReg.SetOTelInterceptor(otelInt)
	staffReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
	staffReg.SetOTelInterceptor(otelInt)
	if custReg.Plane() != commonv1.Plane_PLANE_CUSTOMER || staffReg.Plane() != commonv1.Plane_PLANE_STAFF {
		t.Fatalf("registrar planes = (%v, %v)", custReg.Plane(), staffReg.Plane())
	}

	const (
		custPrefix  = "/testrpc.v1.EchoService/"
		staffPrefix = "/testrpc.v1.AdminEchoService/"
	)
	echoUnary := func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
		switch req.GetValue() {
		case "apperr_conflict":
			sqlCause := errors.New(`ERROR: duplicate key value violates unique constraint "users_email_key" (SQLSTATE 23505)`)
			return nil, apperr.Wrap(sqlCause, apperr.KindConflict, "iam.email_taken", "email is already registered").
				WithRetryable(false).
				WithField("field", "email")
		case "unexpected_sql":
			return nil, errors.New("pgx: dial tcp 10.24.0.99:5432: connection refused")
		default:
			return wrapperspb.String("ok:" + req.GetValue()), nil
		}
	}

	echoStream := func(_ context.Context, req *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
		if err := send(wrapperspb.String("item-1:" + req.GetValue())); err != nil {
			return err
		}
		if req.GetValue() == "stream_apperr" {
			sqlCause := errors.New("SQLSTATE 40001 serialization_failure on shard 3")
			return apperr.Wrap(sqlCause, apperr.KindRateLimited, "stream.throttled", "stream rate limit reached").
				WithRetryable(true).
				WithField("window", "60s")
		}
		return send(wrapperspb.String("item-2:" + req.GetValue()))
	}

	custRT := httpkit.NewRouter()
	custReg.MountRouter(custRT, custSD, func(srv *connect.Server) {
		registerUnaryString(srv, custPrefix+"PublicPing", echoUnary)
		registerServerStreamString(srv, custPrefix+"PublicStream", echoStream)
		registerUnaryString(srv, custPrefix+"AccountSessionOnly", echoUnary)
		registerUnaryString(srv, custPrefix+"AccountMachineRead", echoUnary)
		registerUnaryString(srv, custPrefix+"CustomerEcho", echoUnary)
		registerUnaryString(srv, custPrefix+"CustomerHumanTenantDelete", echoUnary)
		registerServerStreamString(srv, custPrefix+"CustomerStream", echoStream)
	})

	staffRT := httpkit.NewRouter()
	staffReg.MountRouter(staffRT, staffSD, func(srv *connect.Server) {
		registerUnaryString(srv, staffPrefix+"StaffPublicLogin", echoUnary)
		registerUnaryString(srv, staffPrefix+"StaffSessionOnly", echoUnary)
		registerUnaryString(srv, staffPrefix+"StaffInspect", echoUnary)
		registerUnaryString(srv, staffPrefix+"StaffMutate", echoUnary)
		registerServerStreamString(srv, staffPrefix+"StaffStream", echoStream)
	})

	if err := custReg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("custReg.ValidateAllAnnotated unexpected error: %v", err)
	}
	if err := staffReg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("staffReg.ValidateAllAnnotated unexpected error: %v", err)
	}
	if procs := custReg.Procedures(); len(procs) != 7 {
		t.Fatalf("custReg.Procedures() len = %d, want 7", len(procs))
	}
	if procs := staffReg.Procedures(); len(procs) != 5 {
		t.Fatalf("staffReg.Procedures() len = %d, want 5", len(procs))
	}

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	tokens := map[string]authctx.AuthContext{
		"tok_customer_ok": {
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        actorID,
			TenantID:       tenantID,
			Permissions:    []authctx.Permission{permAccountRead, permCustomerRead, permCustomerDelete},
		},
		"tok_customer_noperm": {
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        actorID,
			TenantID:       tenantID,
			Permissions:    []authctx.Permission{"other:read"},
		},
		"tok_customer_noteam": {
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        actorID,
			Permissions:    []authctx.Permission{permAccountRead},
		},
		"tok_customer_suspended": {
			Plane:           authctx.PlaneCustomer,
			CredentialKind:  authctx.CredentialSession,
			ActorID:         actorID,
			TenantID:        tenantID,
			TenantStatus:    "ACTIVE",
			TenantSuspended: true,
			Permissions:     []authctx.Permission{permCustomerRead},
		},
		"tok_machine_ok": {
			Plane:          authctx.PlaneMachine,
			CredentialKind: authctx.CredentialPAT,
			ActorID:        actorID,
			TenantID:       tenantID,
			Permissions:    []authctx.Permission{permAccountRead, permCustomerRead, permCustomerDelete},
		},
		"tok_staff_noperm": {
			Plane:     authctx.PlaneStaff,
			ActorID:   uuid.NewV7(),
			StaffRole: "READONLY",
		},
		"tok_staff_read": {
			Plane:       authctx.PlaneStaff,
			ActorID:     uuid.NewV7(),
			StaffRole:   "READONLY",
			Permissions: []authctx.Permission{authctx.StaffReadOnly},
		},
		"tok_staff_write": {
			Plane:       authctx.PlaneStaff,
			ActorID:     uuid.NewV7(),
			StaffRole:   "SUPERADMIN",
			Permissions: []authctx.Permission{authctx.StaffReadOnly, authctx.StaffWrite},
		},
	}

	authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if raw == "" {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		ac, ok := tokens[raw]
		if !ok {
			return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, "auth.bad_token", "invalid token")
		}
		return ac, nil
	})

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	custSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(custRT, httpkit.DefaultEdgeConfig(), authn, logger))
	custSrv.Start()
	staffSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(staffRT, httpkit.DefaultEdgeConfig(), authn, logger))
	staffSrv.Start()

	callUnary := func(srv *httptest.Server, proc, bearer, payload string) (string, error) {
		cli := rpckit.NewClient(srv.Client(), srv.URL)
		ctx, info := connect.NewClientContext(t.Context())
		if bearer != "" {
			info.RequestHeader().Set("Authorization", "Bearer "+bearer)
		}
		resp, callErr := callUnaryString(ctx, cli, proc, payload)
		if callErr != nil {
			return "", callErr
		}
		return resp.GetValue(), nil
	}

	callStream := func(srv *httptest.Server, proc, bearer, payload string) ([]string, error) {
		cli := rpckit.NewClient(srv.Client(), srv.URL)
		ctx, info := connect.NewClientContext(t.Context())
		if bearer != "" {
			info.RequestHeader().Set("Authorization", "Bearer "+bearer)
		}
		return callServerStreamString(ctx, cli, proc, payload)
	}

	// ① Customer-plane AUTH_REQUIREMENT_PUBLIC: Unary & Server-Streaming succeed anonymously.
	if val, callErr := callUnary(custSrv, custPrefix+"PublicPing", "", "hello"); callErr != nil || val != "ok:hello" {
		t.Fatalf("PublicPing = (%q, %v), want (ok:hello, nil)", val, callErr)
	}
	if items, callErr := callStream(custSrv, custPrefix+"PublicStream", "", "pub"); callErr != nil || len(items) != 2 {
		t.Fatalf("PublicStream = (%v, %v), want 2 items", items, callErr)
	}

	// ② Customer-plane AUTH_SCOPE_ACCOUNT (human-only vs machine-allowed).
	if val, callErr := callUnary(custSrv, custPrefix+"AccountSessionOnly", "tok_customer_noteam", "me"); callErr != nil || val != "ok:me" {
		t.Fatalf("AccountSessionOnly customer = (%q, %v), want ok:me", val, callErr)
	}
	if _, callErr := callUnary(custSrv, custPrefix+"AccountSessionOnly", "tok_machine_ok", "me"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("AccountSessionOnly machine code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if val, callErr := callUnary(custSrv, custPrefix+"AccountMachineRead", "tok_machine_ok", "pat"); callErr != nil || val != "ok:pat" {
		t.Fatalf("AccountMachineRead machine = (%q, %v), want ok:pat", val, callErr)
	}
	// Customer without iam:self:read MUST fail closed on AccountMachineRead (zero magic SelfRead bypass!).
	if _, callErr := callUnary(custSrv, custPrefix+"AccountMachineRead", "tok_customer_noperm", "me"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("AccountMachineRead customer without perm code = %v, want permission_denied", connect.CodeOf(callErr))
	}

	// ③ Customer-plane AUTH_SCOPE_TENANT (allow_machine=true vs allow_machine=false + suspended lifeline).
	if _, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "", "hi"); connect.CodeOf(callErr) != connect.CodeUnauthenticated {
		t.Fatalf("CustomerEcho anonymous code = %v, want unauthenticated", connect.CodeOf(callErr))
	}
	if _, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_customer_noperm", "hi"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("CustomerEcho noperm code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if _, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_staff_read", "hi"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("CustomerEcho staff plane code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if val, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_machine_ok", "pat"); callErr != nil || val != "ok:pat" {
		t.Fatalf("CustomerEcho machine = (%q, %v), want ok:pat", val, callErr)
	}
	if val, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_customer_ok", "tenant"); callErr != nil || val != "ok:tenant" {
		t.Fatalf("CustomerEcho authorized = (%q, %v), want (ok:tenant, nil)", val, callErr)
	}
	// Human-only tenant RPC rejects machine credentials even when carrying the permission!
	if _, callErr := callUnary(custSrv, custPrefix+"CustomerHumanTenantDelete", "tok_machine_ok", "del"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("CustomerHumanTenantDelete machine code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if val, callErr := callUnary(custSrv, custPrefix+"CustomerHumanTenantDelete", "tok_customer_ok", "del"); callErr != nil || val != "ok:del" {
		t.Fatalf("CustomerHumanTenantDelete customer = (%q, %v), want ok:del", val, callErr)
	}
	// Suspended tenant lifeline vs non-lifeline error code.
	if val, callErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_customer_suspended", "life"); callErr != nil || val != "ok:life" {
		t.Fatalf("CustomerEcho suspended lifeline = (%q, %v), want ok:life", val, callErr)
	}
	if _, callErr := callUnary(custSrv, custPrefix+"CustomerHumanTenantDelete", "tok_customer_suspended", "del"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("CustomerHumanTenantDelete suspended code = %v, want permission_denied", connect.CodeOf(callErr))
	} else if ed, ok := rpckit.ExtractErrorDetail(callErr); !ok || ed.GetCode() != authctx.CodeTenantSuspended {
		t.Fatalf("expected %s ErrorDetail, got %+v (ok=%v)", authctx.CodeTenantSuspended, ed, ok)
	}

	if _, callErr := callStream(custSrv, custPrefix+"CustomerStream", "", "hi"); connect.CodeOf(callErr) != connect.CodeUnauthenticated {
		t.Fatalf("CustomerStream anonymous code = %v, want unauthenticated", connect.CodeOf(callErr))
	}
	if _, callErr := callStream(custSrv, custPrefix+"CustomerStream", "tok_customer_noperm", "hi"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("CustomerStream noperm code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if items, callErr := callStream(custSrv, custPrefix+"CustomerStream", "tok_customer_ok", "tenant"); callErr != nil || len(items) != 2 {
		t.Fatalf("CustomerStream authorized = (%v, %v), want 2 items", items, callErr)
	}

	// ④ PLANE_STAFF: public login, session-only, staff:read WITHOUT perm fails closed, staff:read & staff:write enforced uniformly.
	if val, callErr := callUnary(staffSrv, staffPrefix+"StaffPublicLogin", "", "bg"); callErr != nil || val != "ok:bg" {
		t.Fatalf("StaffPublicLogin anonymous = (%q, %v), want ok:bg", val, callErr)
	}
	if val, callErr := callUnary(staffSrv, staffPrefix+"StaffSessionOnly", "tok_staff_noperm", "me"); callErr != nil || val != "ok:me" {
		t.Fatalf("StaffSessionOnly staff without perms = (%q, %v), want ok:me", val, callErr)
	}
	if _, callErr := callUnary(staffSrv, staffPrefix+"StaffInspect", "", "audit"); connect.CodeOf(callErr) != connect.CodeUnauthenticated {
		t.Fatalf("StaffInspect anonymous code = %v, want unauthenticated", connect.CodeOf(callErr))
	}
	if _, callErr := callUnary(staffSrv, staffPrefix+"StaffInspect", "tok_customer_ok", "audit"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("StaffInspect customer plane code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if _, callErr := callUnary(staffSrv, staffPrefix+"StaffInspect", "tok_staff_noperm", "audit"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("StaffInspect staff WITHOUT staff:read MUST fail closed, got %v", connect.CodeOf(callErr))
	}
	if val, callErr := callUnary(staffSrv, staffPrefix+"StaffInspect", "tok_staff_read", "audit"); callErr != nil || val != "ok:audit" {
		t.Fatalf("StaffInspect authorized = (%q, %v), want (ok:audit, nil)", val, callErr)
	}
	if _, callErr := callUnary(staffSrv, staffPrefix+"StaffMutate", "tok_staff_read", "mut"); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("StaffMutate readonly staff code = %v, want permission_denied", connect.CodeOf(callErr))
	}
	if val, callErr := callUnary(staffSrv, staffPrefix+"StaffMutate", "tok_staff_write", "mut"); callErr != nil || val != "ok:mut" {
		t.Fatalf("StaffMutate write staff = (%q, %v), want ok:mut", val, callErr)
	}
	if items, callErr := callStream(staffSrv, staffPrefix+"StaffStream", "tok_staff_read", "audit"); callErr != nil || len(items) != 2 {
		t.Fatalf("StaffStream authorized = (%v, %v), want 2 items", items, callErr)
	}

	// ⑤ apperr.Error -> connect.Error + commonv1.ErrorDetail round-trip without leaking SQL causes (Unary & Streaming).
	_, conflictErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_customer_ok", "apperr_conflict")
	if connect.CodeOf(conflictErr) != connect.CodeAlreadyExists {
		t.Fatalf("conflictErr code = %v, want already_exists", connect.CodeOf(conflictErr))
	}
	if strings.Contains(conflictErr.Error(), "23505") || strings.Contains(conflictErr.Error(), "users_email_key") {
		t.Fatalf("SQL cause leaked in Unary ConnectError: %v", conflictErr)
	}
	detail, ok := rpckit.ExtractErrorDetail(conflictErr)
	if !ok {
		t.Fatalf("expected commonv1.ErrorDetail in ConnectError details: %v", conflictErr)
	}
	if detail.GetCode() != "iam.email_taken" || detail.GetRetryable() || detail.GetMetadata()["field"] != "email" {
		t.Fatalf("unexpected Unary ErrorDetail: %+v", detail)
	}
	if !strings.Contains(logBuf.String(), `"error_code":"iam.email_taken"`) || !strings.Contains(logBuf.String(), "23505") {
		t.Fatalf("expected WideEvent to record both error_code and internal_error SQL cause, got: %s", logBuf.String())
	}

	partialItems, streamErr := callStream(custSrv, custPrefix+"CustomerStream", "tok_customer_ok", "stream_apperr")
	if len(partialItems) != 1 || partialItems[0] != "item-1:stream_apperr" {
		t.Fatalf("expected first streamed item before error, got %v", partialItems)
	}
	if connect.CodeOf(streamErr) != connect.CodeResourceExhausted {
		t.Fatalf("streamErr code = %v, want resource_exhausted", connect.CodeOf(streamErr))
	}
	if strings.Contains(streamErr.Error(), "40001") || strings.Contains(streamErr.Error(), "shard 3") {
		t.Fatalf("SQL cause leaked in Streaming EndStreamResponse error: %v", streamErr)
	}
	streamDetail, ok := rpckit.ExtractErrorDetail(streamErr)
	if !ok || streamDetail.GetCode() != "stream.throttled" || !streamDetail.GetRetryable() || streamDetail.GetMetadata()["window"] != "60s" {
		t.Fatalf("unexpected Streaming ErrorDetail: %+v (ok=%v)", streamDetail, ok)
	}

	_, unexpectedErr := callUnary(custSrv, custPrefix+"CustomerEcho", "tok_customer_ok", "unexpected_sql")
	if connect.CodeOf(unexpectedErr) != connect.CodeInternal {
		t.Fatalf("unexpectedErr code = %v, want internal", connect.CodeOf(unexpectedErr))
	}
	if strings.Contains(unexpectedErr.Error(), "10.24.0.99") {
		t.Fatalf("internal IP leaked in ConnectError: %v", unexpectedErr)
	}

	// ⑥ Verify otelconnect spans recorded for both Unary and Streaming RPCs.
	spans := prov.Spans()
	if len(spans) == 0 {
		t.Fatal("expected otelconnect to record RPC server spans")
	}
	var sawUnarySpan, sawStreamSpan bool
	for _, sp := range spans {
		if strings.HasSuffix(sp.Name, "CustomerEcho") {
			sawUnarySpan = true
		}
		if strings.HasSuffix(sp.Name, "CustomerStream") {
			sawStreamSpan = true
		}
	}
	if !sawUnarySpan || !sawStreamSpan {
		t.Fatalf("expected both CustomerEcho and CustomerStream spans, sawUnary=%v sawStream=%v", sawUnarySpan, sawStreamSpan)
	}
}

func TestServiceAuthMismatchAndMissingFailClosed(t *testing.T) {
	t.Parallel()

	staffSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "WrongPlaneService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "Ping",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
		},
	})
	noSvcAuthSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "MissingSvcAuthService",
		Methods: []rpckittest.MethodSpec{
			{
				Name: "Ping",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
		},
	})
	unspecifiedSvcSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "UnspecifiedSvcAuthService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_UNSPECIFIED},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "Ping",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
		},
	})

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	mux := http.NewServeMux()
	const wrongPrefix = "/testrpc.v1.WrongPlaneService/"
	var executed bool
	reg.Mount(mux, staffSD, func(srv *connect.Server) {
		registerUnaryString(srv, wrongPrefix+"Ping", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			executed = true
			return wrapperspb.String("nope"), nil
		})
	})
	reg.Mount(nil, noSvcAuthSD, nil)
	reg.Mount(nil, unspecifiedSvcSD, nil)

	valErr := reg.ValidateAllAnnotated()
	if valErr == nil {
		t.Fatal("expected ValidateAllAnnotated to reject mismatched/missing/unspecified service_auth")
	}
	for _, want := range []string{"WrongPlaneService", "MissingSvcAuthService", "UnspecifiedSvcAuthService"} {
		if !strings.Contains(valErr.Error(), want) {
			t.Fatalf("ValidateAllAnnotated error missing %q: %v", want, valErr)
		}
	}

	srv := httptest.NewTestServer(t, mux)
	srv.Start()
	cli := rpckit.NewClient(srv.Client(), srv.URL)
	if _, err := callUnaryString(t.Context(), cli, wrongPrefix+"Ping", "probe"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("mismatched plane runtime code = %v, want permission_denied", connect.CodeOf(err))
	}
	if executed {
		t.Fatal("handler on mismatched plane service MUST NOT execute")
	}
}

func TestMethodAuthValidationMatrixRejectsAllInvalidCombinations(t *testing.T) {
	t.Parallel()

	t.Run("customer_plane_invalid_rules", func(t *testing.T) {
		t.Parallel()
		badSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadCustomerService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			Methods: []rpckittest.MethodSpec{
				{Name: "MissingAuth"},
				{Name: "MissingStreamAuth", ServerStreaming: true},
				{Name: "UnspecifiedAuth", Auth: &commonv1.MethodAuthRule{}},
				{Name: "PublicWithScope", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT}},
				{Name: "PublicWithMachine", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, AllowMachine: true}},
				{Name: "PublicWithPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, Permission: "public"}},
				{Name: "PublicWithSkipRenewal", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, SkipSessionRenewal: true}},
				{Name: "CustomerNoScope", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "resource:read"}},
				{Name: "AccountHumanWithPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT, Permission: "iam:self:read"}},
				{Name: "AccountMachineNoPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT, AllowMachine: true}},
				{Name: "AccountMachineStaffPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT, AllowMachine: true, Permission: "staff:read"}},
				{Name: "AccountMachineReservedAuth", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT, AllowMachine: true, Permission: "authenticated"}},
				{Name: "TenantNoPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT}},
				{Name: "TenantPublicPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, Permission: "public"}},
				{Name: "TenantAuthPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, Permission: "authenticated"}},
				{Name: "TenantStaffPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, Permission: "staff:read"}},
				{Name: "WhitespacePerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, Permission: " resource:read "}},
			},
		})

		reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		mux := http.NewServeMux()
		const prefix = "/testrpc.v1.BadCustomerService/"
		var handlerExecuted bool
		reg.Mount(mux, badSD, func(srv *connect.Server) {
			registerUnaryString(srv, prefix+"MissingAuth", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				handlerExecuted = true
				return wrapperspb.String("never"), nil
			})
			registerServerStreamString(srv, prefix+"MissingStreamAuth", func(_ context.Context, _ *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
				handlerExecuted = true
				return send(wrapperspb.String("never"))
			})
		})

		valErr := reg.ValidateAllAnnotated()
		joined, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](valErr)
		if !ok {
			t.Fatalf("expected joined annotation errors, got %v", valErr)
		}
		if len(joined.Unwrap()) != 17 {
			t.Fatalf("got %d validation errors, want 17: %v", len(joined.Unwrap()), valErr)
		}
		for _, err := range joined.Unwrap() {
			if _, ok := errors.AsType[*rpckit.ProcedureAnnotationTestError](err); !ok {
				t.Fatalf("expected ProcedureAnnotationTestError, got %T: %v", err, err)
			}
		}

		srv := httptest.NewTestServer(t, mux)
		srv.Start()

		cli := rpckit.NewClient(srv.Client(), srv.URL)
		if _, err := callUnaryString(t.Context(), cli, prefix+"MissingAuth", "probe"); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("unannotated Unary code = %v, want permission_denied", connect.CodeOf(err))
		}
		if _, err := callServerStreamString(t.Context(), cli, prefix+"MissingStreamAuth", "probe"); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("unannotated Stream code = %v, want permission_denied", connect.CodeOf(err))
		}
		if handlerExecuted {
			t.Fatal("unannotated handler body MUST NOT execute")
		}
	})

	t.Run("staff_plane_invalid_rules", func(t *testing.T) {
		t.Parallel()
		badSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadStaffService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
			Methods: []rpckittest.MethodSpec{
				{Name: "StaffWithScope", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT}},
				{Name: "StaffWithMachine", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, AllowMachine: true}},
				{Name: "StaffNonStaffPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "iam:tenant:read"}},
				{Name: "StaffBarePrefix", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "staff:"}},
				{Name: "StaffPublicWithSkipRenewal", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, SkipSessionRenewal: true}},
			},
		})
		reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
		reg.Mount(nil, badSD, nil)
		joined, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](reg.ValidateAllAnnotated())
		if !ok || len(joined.Unwrap()) != 5 {
			t.Fatalf("expected 5 staff validation errors, got %v", reg.ValidateAllAnnotated())
		}
	})

	t.Run("internal_plane_invalid_rules", func(t *testing.T) {
		t.Parallel()
		badSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadInternalService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			Methods: []rpckittest.MethodSpec{
				{Name: "InternalPublic", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
				{Name: "InternalWithScope", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT}},
				{Name: "InternalWithMachine", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, AllowMachine: true}},
				{Name: "InternalWithPerm", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "internal:run"}},
				{Name: "InternalWithSkipRenewal", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, SkipSessionRenewal: true}},
			},
		})
		reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
		reg.Mount(nil, badSD, nil)
		joined, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](reg.ValidateAllAnnotated())
		if !ok || len(joined.Unwrap()) != 5 {
			t.Fatalf("expected 5 internal validation errors, got %v", reg.ValidateAllAnnotated())
		}
	})
}

func TestInternalServerAndClientInterceptorsUnaryStreamingAndTrustedTracePropagation(t *testing.T) {
	t.Parallel()

	secret := config.NewSecret("s2s-shared-workload-secret")

	// Disabled ServerConfig skips HTTP listener validation; enabled ServerConfig enforces it.
	disabledCfg := rpckit.DefaultServerConfig("")
	if disabledCfg.Enabled {
		t.Fatal("expected DefaultServerConfig.Enabled to default to false")
	}
	if err := disabledCfg.Validate(); err != nil {
		t.Fatalf("disabled ServerConfig.Validate failed: %v", err)
	}
	disabledCfg.Enabled = true
	if err := disabledCfg.Validate(); err == nil {
		t.Fatal("expected enabled ServerConfig with empty addr to fail Validate")
	}

	srvCfg := rpckit.DefaultServerConfig("127.0.0.1:0")
	srvCfg.Enabled = true
	srvCfg.SharedSecret = secret
	if err := srvCfg.Validate(); err != nil {
		t.Fatalf("srvCfg.Validate: %v", err)
	}

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "internalrpc.v1",
		Name:    "ControlService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "VerifyGrant",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
			},
			{
				Name:            "WatchSignals",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
				ServerStreaming: true,
			},
		},
	})

	prov := telemetrytest.NewProviders(t)

	serverOTel, err := rpckit.NewOTelInterceptor(
		true,
		otelconnect.WithTracerProvider(prov.TracerProvider),
		otelconnect.WithPropagator(propagation.TraceContext{}),
	)
	if err != nil {
		t.Fatalf("NewOTelInterceptor(trustRemote=true): %v", err)
	}

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.SetOTelInterceptor(serverOTel)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(srvCfg.SharedSecret))
	mux := http.NewServeMux()
	const prefix = "/internalrpc.v1.ControlService/"

	reg.Mount(mux, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"VerifyGrant", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			if _, hasDL := ctx.Deadline(); !hasDL {
				return nil, errors.New("missing deadline")
			}
			return wrapperspb.String("verified:" + req.GetValue()), nil
		})
		registerServerStreamString(srv, prefix+"WatchSignals", func(ctx context.Context, req *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			if _, hasDL := ctx.Deadline(); !hasDL {
				return errors.New("missing stream deadline")
			}
			return send(wrapperspb.String("signal:" + req.GetValue()))
		})
	})

	if valErr := reg.ValidateAllAnnotated(); valErr != nil {
		t.Fatalf("ValidateAllAnnotated: %v", valErr)
	}

	srv := httptest.NewTestServer(t, mux)
	srv.Start()

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = secret
	cliCfg.DefaultCallTimeout = 3 * time.Second
	if valErr := cliCfg.Validate(); valErr != nil {
		t.Fatalf("cliCfg.Validate: %v", valErr)
	}

	httpCli := rpckit.NewHTTPClient(cliCfg)
	if httpCli.Timeout != cliCfg.HTTP.Timeout {
		t.Fatalf("NewHTTPClient timeout = %v, want %v", httpCli.Timeout, cliCfg.HTTP.Timeout)
	}

	cliInt := rpckit.NewClientInterceptor(
		cliCfg,
		otelconnect.WithTracerProvider(prov.TracerProvider),
		otelconnect.WithPropagator(propagation.TraceContext{}),
	)

	parentCtx, parentSpan := prov.TracerProvider.Tracer("test").Start(t.Context(), "caller_root")
	wantTraceID := parentSpan.SpanContext().TraceID().String()

	cli := rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{cliInt})
	resp, err := callUnaryString(parentCtx, cli, prefix+"VerifyGrant", "grant_1")
	if err != nil || resp.GetValue() != "verified:grant_1" {
		t.Fatalf("VerifyGrant = (%v, %v), want verified:grant_1", resp, err)
	}

	gotSignals, err := callServerStreamString(parentCtx, cli, prefix+"WatchSignals", "cell_a")
	if err != nil {
		t.Fatalf("WatchSignals stream error: %v", err)
	}
	parentSpan.End()

	if len(gotSignals) != 1 || gotSignals[0] != "signal:cell_a" {
		t.Fatalf("gotSignals = %v, want [signal:cell_a]", gotSignals)
	}

	var matchedServerTrace bool
	for _, sp := range prov.Spans() {
		if strings.HasSuffix(sp.Name, "VerifyGrant") && sp.SpanContext.TraceID().String() == wantTraceID {
			matchedServerTrace = true
		}
	}
	if !matchedServerTrace {
		t.Fatalf("expected server span to inherit trusted remote trace ID %s", wantTraceID)
	}

	badCfg := cliCfg
	badCfg.SharedSecret = config.NewSecret("wrong-token")
	badCli := rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(badCfg)})
	if _, err := callUnaryString(t.Context(), badCli, prefix+"VerifyGrant", "x"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("wrong token Unary code = %v, want unauthenticated", connect.CodeOf(err))
	}

	rawCli := rpckit.NewClient(srv.Client(), srv.URL)
	noDeadlineCtx, noDeadlineInfo := connect.NewClientContext(t.Context())
	noDeadlineInfo.RequestHeader().Set("X-Memoh-Internal-Token", "s2s-shared-workload-secret")
	if _, err := callUnaryString(noDeadlineCtx, rawCli, prefix+"VerifyGrant", "x"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing deadline code = %v, want invalid_argument", connect.CodeOf(err))
	}

	invalidCli := rpckit.DefaultClientConfig("not-a-valid-url")
	if err := invalidCli.Validate(); err == nil {
		t.Fatal("expected invalid base_url to fail ClientConfig.Validate")
	}
}

func TestClientInterceptorKeepsServerErrorAfterSendEOF(t *testing.T) {
	t.Parallel()

	const procedure = "/internalrpc.v1.StreamService/Relay"
	connectSrv := connect.NewServer()
	connectSrv.Register(connect.Method{
		Spec: connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: procedure},
		Handler: func(context.Context, connect.Spec, connect.ServerStream) error {
			return connect.NewError(connect.CodeUnauthenticated, "rejected before reading")
		},
	})

	cfg := rpckit.DefaultClientConfig("http://in-process")
	cli := connect.NewClient(connectinprocess.New(connectSrv), rpckit.NewClientInterceptor(cfg))
	stream, err := cli.CallClientStream(t.Context(), connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: procedure})
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	if sendErr := stream.Send(wrapperspb.String("line")); !errors.Is(sendErr, io.EOF) {
		t.Fatalf("Send after rejection = %v, want io.EOF", sendErr)
	}
	if recvErr := stream.Receive(new(wrapperspb.StringValue)); connect.CodeOf(recvErr) != connect.CodeUnauthenticated {
		t.Fatalf("Receive after Send EOF = %v, want unauthenticated", recvErr)
	}
}

func TestInternalPlaneFailsClosedOnEmptySecretAndRejectsPlaneMachineShortcut(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "internalrpc.v1",
		Name:    "GuardService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "InternalUnary",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
			},
			{
				Name:            "InternalStream",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
				ServerStreaming: true,
			},
		},
	})
	const prefix = "/internalrpc.v1.GuardService/"

	emptySecretReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	emptySecretReg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(config.Secret{}))
	emptyMux := http.NewServeMux()
	emptySecretReg.Mount(emptyMux, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"InternalUnary", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("unexpected"), nil
		})
		registerServerStreamString(srv, prefix+"InternalStream", func(_ context.Context, _ *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			return send(wrapperspb.String("unexpected"))
		})
	})
	emptySrv := httptest.NewTestServer(t, emptyMux)
	emptySrv.Start()

	dlCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	emptyCli := rpckit.NewClient(emptySrv.Client(), emptySrv.URL)
	if _, uErr := callUnaryString(dlCtx, emptyCli, prefix+"InternalUnary", "ping"); connect.CodeOf(uErr) != connect.CodeUnauthenticated {
		t.Fatalf("empty secret Unary err = %v, want unauthenticated", uErr)
	}
	if _, sErr := callServerStreamString(dlCtx, emptyCli, prefix+"InternalStream", "ping"); connect.CodeOf(sErr) != connect.CodeUnauthenticated {
		t.Fatalf("empty secret Stream err = %v, want unauthenticated", sErr)
	}

	machineReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	machineRt := httpkit.NewRouter()
	machineReg.MountRouter(machineRt, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"InternalUnary", func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("unexpected"), nil
		})
		registerServerStreamString(srv, prefix+"InternalStream", func(_ context.Context, _ *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			return send(wrapperspb.String("unexpected"))
		})
	})
	machineAuth := httpkit.AuthenticatorFunc(func(*http.Request) (authctx.AuthContext, error) {
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			ActorID:        uuid.NewV7(),
			TenantID:       uuid.NewV7(),
			CredentialKind: authctx.CredentialTenantAPIKey,
		}, nil
	})
	machineSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(machineRt, httpkit.DefaultEdgeConfig(), machineAuth, nil))
	machineSrv.Start()

	machineCli := rpckit.NewClient(machineSrv.Client(), machineSrv.URL)
	_, muErr := callUnaryString(dlCtx, machineCli, prefix+"InternalUnary", "ping")
	if connect.CodeOf(muErr) != connect.CodePermissionDenied {
		t.Fatalf("PlaneMachine on PLANE_INTERNAL Unary code = %v, want permission_denied", connect.CodeOf(muErr))
	}
	if ed, ok := rpckit.ExtractErrorDetail(muErr); !ok || ed.GetCode() != "auth.internal_only" {
		t.Fatalf("expected auth.internal_only ErrorDetail, got %+v (ok=%v)", ed, ok)
	}

	if _, msErr := callServerStreamString(dlCtx, machineCli, prefix+"InternalStream", "ping"); connect.CodeOf(msErr) != connect.CodePermissionDenied {
		t.Fatalf("PlaneMachine on PLANE_INTERNAL Stream code = %v, want permission_denied", connect.CodeOf(msErr))
	}
}

func TestPreInterceptorAndCanonicalErrorDetailParity(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "ParityService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{Name: "Echo", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
		},
	})
	const prefix = "/testrpc.v1.ParityService/"

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	rt := httpkit.NewRouter()
	reg.MountRouter(rt, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"Echo", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			switch req.GetValue() {
			case "soft_locked":
				return nil, apperr.New(apperr.KindSoftLocked, "billing.soft_locked", "tenant is soft locked")
			case "precondition":
				return nil, apperr.New(apperr.KindPrecondition, "tenant.invalid_state", "tenant cannot be modified in current state")
			case "dependency":
				return nil, apperr.New(apperr.KindDependency, "upstream.down", "upstream unavailable").WithRetryAfter(4 * time.Second)
			case "canceled":
				return nil, context.Canceled
			case "deadline":
				return nil, context.DeadlineExceeded
			case "raw_connect":
				return nil, connect.NewError(connect.CodeFailedPrecondition, "precondition failed")
			case "raw_connect_retry":
				if info, ok := connect.CallInfoForServerContext(ctx); ok {
					info.ResponseHeader().Set(httpkit.HeaderRetryAfter, "7")
				}
				return nil, connect.NewError(connect.CodeResourceExhausted, "throttled")
			case "remote_connect":
				return nil, connect.NewError(connect.CodePermissionDenied, "upstream secret").WithRemote()
			default:
				return wrapperspb.String("ok"), nil
			}
		})
	}, connecthttp.WithReadMaxBytes(32))

	prov := telemetrytest.NewProviders(t)
	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), nil, nil, otelhttp.WithTracerProvider(prov.TracerProvider)))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL, connecthttp.WithProtoJSON())

	postJSON := func(path, contentType, body, method string) (int, []byte) {
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Request-ID", "req-rpc-pre")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, b
	}

	for _, tc := range []struct {
		name       string
		path       string
		method     string
		ct         string
		body       string
		wantStatus int
		wantCode   string
	}{
		{name: "unknown_procedure_404", path: prefix + "DoesNotExist", method: http.MethodPost, ct: "application/json", body: `{}`, wantStatus: http.StatusNotFound, wantCode: "rpc.procedure_not_found"},
		{name: "wrong_method_405", path: prefix + "Echo", method: http.MethodGet, ct: "application/json", body: "", wantStatus: http.StatusMethodNotAllowed, wantCode: "http.method_not_allowed"},
		{name: "unsupported_media_415", path: prefix + "Echo", method: http.MethodPost, ct: "text/plain", body: "hi", wantStatus: http.StatusUnsupportedMediaType, wantCode: "http.unsupported_media_type"},
		{name: "malformed_json_400", path: prefix + "Echo", method: http.MethodPost, ct: "application/json", body: "{not json", wantStatus: http.StatusBadRequest, wantCode: "rpc.invalid_argument"},
		{name: "max_bytes_413", path: prefix + "Echo", method: http.MethodPost, ct: "application/json", body: `{"value":"` + strings.Repeat("x", 128) + `"}`, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "http.payload_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statusCode, raw := postJSON(tc.path, tc.ct, tc.body, tc.method)
			if statusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", statusCode, tc.wantStatus, raw)
			}
			var decoded struct {
				Details []struct {
					Type  string `json:"type"`
					Value string `json:"value"`
				} `json:"details"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded.Details) == 0 {
				t.Fatalf("expected Connect JSON ErrorDetail, got %q (%v)", raw, err)
			}
		})
	}

	_, softErr := callUnaryString(t.Context(), cli, prefix+"Echo", "soft_locked")
	if ed, ok := rpckit.ExtractErrorDetail(softErr); !ok || ed.GetKind() != "soft_locked" || ed.GetHttpStatus() != http.StatusPaymentRequired || ed.GetRequestId() == "" || ed.GetTraceId() == "" {
		t.Fatalf("unexpected soft_locked ErrorDetail: %+v (ok=%v)", ed, ok)
	}

	depCtx, depInfo := connect.NewClientContext(t.Context())
	_, depErr := callUnaryString(depCtx, cli, prefix+"Echo", "dependency")
	if ed, ok := rpckit.ExtractErrorDetail(depErr); !ok || connect.CodeOf(depErr) != connect.CodeUnavailable || ed.GetHttpStatus() != http.StatusServiceUnavailable || ed.GetRetryAfterMs() != 4000 || !ed.GetRetryable() {
		t.Fatalf("unexpected dependency ErrorDetail: %+v (err=%v)", ed, depErr)
	}
	if gotRetry := depInfo.ResponseHeader().Get("Retry-After"); gotRetry != "4" {
		t.Fatalf("expected Retry-After=4 on Connect response header, got %q (%v)", gotRetry, depErr)
	}

	_, cancErr := callUnaryString(t.Context(), cli, prefix+"Echo", "canceled")
	if ed, ok := rpckit.ExtractErrorDetail(cancErr); !ok || ed.GetCode() != "rpc.canceled" || ed.GetKind() != "canceled" {
		t.Fatalf("unexpected canceled ErrorDetail: %+v", ed)
	}

	_, dlErr := callUnaryString(t.Context(), cli, prefix+"Echo", "deadline")
	if ed, ok := rpckit.ExtractErrorDetail(dlErr); !ok || ed.GetCode() != "rpc.deadline_exceeded" || ed.GetKind() != "timeout" {
		t.Fatalf("unexpected deadline ErrorDetail: %+v", ed)
	}

	_, preErr := callUnaryString(t.Context(), cli, prefix+"Echo", "precondition")
	if connect.CodeOf(preErr) != connect.CodeFailedPrecondition {
		t.Fatalf("precondition code = %v, want failed_precondition", connect.CodeOf(preErr))
	}
	if ed, ok := rpckit.ExtractErrorDetail(preErr); !ok || ed.GetCode() != "tenant.invalid_state" || ed.GetKind() != "failed_precondition" || ed.GetHttpStatus() != http.StatusConflict {
		t.Fatalf("unexpected precondition ErrorDetail: %+v (ok=%v)", ed, ok)
	}

	_, rawErr := callUnaryString(t.Context(), cli, prefix+"Echo", "raw_connect")
	if ed, ok := rpckit.ExtractErrorDetail(rawErr); !ok || ed.GetCode() != "rpc.failed_precondition" || ed.GetKind() != "failed_precondition" || ed.GetHttpStatus() != http.StatusConflict {
		t.Fatalf("expected enriched ErrorDetail on raw *connect.Error, got %+v (ok=%v)", ed, ok)
	}

	retryCtx, retryInfo := connect.NewClientContext(t.Context())
	_, rawRetryErr := callUnaryString(retryCtx, cli, prefix+"Echo", "raw_connect_retry")
	if ed, ok := rpckit.ExtractErrorDetail(rawRetryErr); !ok || ed.GetRetryAfterMs() != 7000 || !ed.GetRetryable() || retryInfo.ResponseHeader().Get("Retry-After") != "7" {
		t.Fatalf("expected Retry-After=7 enrichment on raw *connect.Error, got detail=%+v header=%q", ed, retryInfo.ResponseHeader().Get("Retry-After"))
	}

	_, remoteErr := callUnaryString(t.Context(), cli, prefix+"Echo", "remote_connect")
	if connect.CodeOf(remoteErr) != connect.CodeInternal || strings.Contains(remoteErr.Error(), "upstream secret") {
		t.Fatalf("expected remote *connect.Error to be scrubbed to internal, got %v", remoteErr)
	}
}

func TestMetricsOnlyOTelInterceptorPreservesRecordingSpanAndRecordsMetrics(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "EdgeSpanService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{Name: "UnaryFail", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
			{Name: "StreamFail", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}, ServerStreaming: true},
		},
	})
	const prefix = "/testrpc.v1.EdgeSpanService/"

	prov := telemetrytest.NewProviders(t)

	otelInt, err := rpckit.NewMetricsOnlyOTelInterceptor(otelconnect.WithMeterProvider(prov.MeterProvider))
	if err != nil {
		t.Fatalf("NewMetricsOnlyOTelInterceptor failed: %v", err)
	}

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.SetOTelInterceptor(otelInt)
	rt := httpkit.NewRouter()
	reg.MountRouter(rt, sd, func(srv *connect.Server) {
		registerUnaryString(srv, prefix+"UnaryFail", func(ctx context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			sp := trace.SpanFromContext(ctx)
			if !sp.IsRecording() {
				return nil, errors.New("expected recording edge span on unary ctx")
			}
			sp.AddEvent("feature_flag.evaluation", trace.WithAttributes(
				attribute.String("feature_flag.key", "exp.unary"),
				attribute.Bool("feature_flag.result.value", true),
			))
			return nil, apperr.New(apperr.KindInvalidInput, "iam.bad_input", "invalid input")
		})
		registerServerStreamString(srv, prefix+"StreamFail", func(ctx context.Context, _ *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			sp := trace.SpanFromContext(ctx)
			if !sp.IsRecording() {
				return errors.New("expected recording edge span on stream ctx")
			}
			sp.AddEvent("feature_flag.evaluation", trace.WithAttributes(
				attribute.String("feature_flag.key", "exp.stream"),
				attribute.Bool("feature_flag.result.value", false),
			))
			if sendErr := send(wrapperspb.String("chunk1")); sendErr != nil {
				return sendErr
			}
			return apperr.Wrap(errors.New("downstream broken pipe"), apperr.KindInternal, "stream.boom", "stream failed").WithRetryable(true)
		})
	})

	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		rt,
		httpkit.DefaultEdgeConfig(),
		nil,
		nil,
		otelhttp.WithTracerProvider(prov.TracerProvider),
		otelhttp.WithMeterProvider(prov.MeterProvider),
	))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)
	if _, uErr := callUnaryString(t.Context(), cli, prefix+"UnaryFail", "go"); connect.CodeOf(uErr) != connect.CodeInvalidArgument {
		t.Fatalf("UnaryFail code = %v, want invalid_argument", connect.CodeOf(uErr))
	}

	if _, sErr := callServerStreamString(t.Context(), cli, prefix+"StreamFail", "go"); connect.CodeOf(sErr) != connect.CodeInternal {
		t.Fatalf("StreamFail code = %v, want internal", connect.CodeOf(sErr))
	}

	spans := prov.Spans()
	if len(spans) != 2 {
		t.Fatalf("expected exactly 2 server spans (1 unary + 1 stream), got %d", len(spans))
	}

	wantCodes := []string{"iam.bad_input", "stream.boom"}
	wantKinds := []string{"invalid_input", "internal"}
	wantFlags := []string{"exp.unary", "exp.stream"}
	for i, sp := range spans {
		if sp.Status.Code != codes.Error {
			t.Fatalf("span[%d] Status.Code = %v, want codes.Error", i, sp.Status.Code)
		}
		attrs := make(map[string]string, len(sp.Attributes))
		for _, kv := range sp.Attributes {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		if attrs["apperr.code"] != wantCodes[i] || attrs["apperr.kind"] != wantKinds[i] {
			t.Fatalf("span[%d] apperr = (%q, %q), want (%q, %q) (attrs=%v)", i, attrs["apperr.code"], attrs["apperr.kind"], wantCodes[i], wantKinds[i], attrs)
		}
		var sawException, sawFlag bool
		for _, ev := range sp.Events {
			switch ev.Name {
			case "exception":
				sawException = true
			case "feature_flag.evaluation":
				for _, kv := range ev.Attributes {
					if string(kv.Key) == "feature_flag.key" && kv.Value.AsString() == wantFlags[i] {
						sawFlag = true
					}
				}
			}
		}
		if !sawFlag {
			t.Fatalf("span[%d] missing feature_flag.evaluation event (events=%+v)", i, sp.Events)
		}
		if i == 1 && !sawException {
			t.Fatalf("stream span missing exception event from span.RecordError (events=%+v)", sp.Events)
		}
	}

	if !prov.HasMetric(t, "rpc.server.call.duration") {
		t.Fatal("expected otelconnect to record rpc.server.call.duration metric")
	}
}

func TestRegistrarTypedSecurityStageOrdering(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "StageOrderService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name:    "Submit",
				Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				Captcha: &commonv1.CaptchaRule{Action: "stage_submit"},
			},
		},
	})
	const proc = "/testrpc.v1.StageOrderService/Submit"

	var stages []string
	recordStage := func(name string) connect.ServerInterceptor {
		return func(next connect.ServerFunc) connect.ServerFunc {
			return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
				stages = append(stages, name)
				return next(ctx, spec, stream)
			}
		}
	}

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	if got := len(reg.ServerInterceptors()); got != 2 {
		t.Fatalf("bare registrar interceptor count = %d, want 2 (recovery + auth)", got)
	}
	reg.SetOTelInterceptor(recordStage("otel"))
	reg.UseBeforeAuth(recordStage("pre_auth"))
	reg.SetCaptchaVerifier(&captchaStageVerifier{onVerify: func() { stages = append(stages, "captcha") }})
	reg.Use(recordStage("post_auth"))
	if got := len(reg.ServerInterceptors()); got != 6 {
		t.Fatalf("full registrar interceptor count = %d, want 6 (otel + recovery + pre_auth + auth + captcha + post_auth)", got)
	}

	rt := httpkit.NewRouter()
	reg.MountRouter(rt, sd, func(srv *connect.Server) {
		registerUnaryString(srv, proc, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			stages = append(stages, "handler")
			return req, nil
		})
	})
	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), nil, nil))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)
	if _, err := callUnaryString(t.Context(), cli, proc, "go"); err != nil {
		t.Fatalf("StageOrderService/Submit error = %v", err)
	}
	want := "otel,pre_auth,captcha,post_auth,handler"
	if got := strings.Join(stages, ","); got != want {
		t.Fatalf("stage execution order = %q, want %q", got, want)
	}

	// Clearing OTel via SetOTelInterceptor(nil) drops only the OTel slot.
	reg.SetOTelInterceptor(nil)
	if got := len(reg.ServerInterceptors()); got != 5 {
		t.Fatalf("registrar interceptor count after SetOTelInterceptor(nil) = %d, want 5", got)
	}
}

func (v *captchaStageVerifier) VerifyRequest(context.Context, rpckit.CaptchaVerifyInput) error {
	if v.onVerify != nil {
		v.onVerify()
	}
	return nil
}

func TestReceiveCodeUnknownIsSanitizedWithoutLeakingRawIOError(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "ReadErrService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{Name: "Ping", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
		},
	})
	const proc = "/testrpc.v1.ReadErrService/Ping"

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.Mount(nil, sd, nil)

	srv := connect.NewServer(reg.ServerInterceptors()...)
	registerUnaryString(srv, proc, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
		return req, nil
	})

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	ctx, we := telemetry.NewWideEvent(t.Context())

	rawCause := errors.New("read tcp 10.24.0.5:44321->10.24.0.9:5432: connection reset by peer")
	streamErr := connect.Errorf(connect.CodeUnknown, "read message: %s", rawCause).WithCause(rawCause)
	callErr := srv.Call(ctx, proc, &connect.CallInfo{Protocol: connect.ProtocolNameConnect}, failingReceiveStream{err: streamErr})
	we.Emit(ctx, logger, "rpc_request", http.StatusInternalServerError, time.Millisecond)

	if connect.CodeOf(callErr) != connect.CodeInternal {
		t.Fatalf("CodeUnknown receive error code = %v, want internal (%v)", connect.CodeOf(callErr), callErr)
	}
	if strings.Contains(callErr.Error(), "10.24.0.5") || strings.Contains(callErr.Error(), "connection reset") {
		t.Fatalf("CodeUnknown receive error leaked raw IO message on wire: %v", callErr)
	}
	ed, ok := rpckit.ExtractErrorDetail(callErr)
	if !ok || ed.GetCode() != apperr.CodeInternalError {
		t.Fatalf("expected internal_error ErrorDetail, got ok=%v ed=%+v", ok, ed)
	}
	if !strings.Contains(logBuf.String(), "connection reset by peer") {
		t.Fatalf("expected WideEvent internal_error to preserve underlying IO cause, got: %s", logBuf.String())
	}
}

func TestReadMaxBytesRegistrarDefaultsAndLargeClientResponse(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "BulkService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{Name: "Echo", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
		},
	})
	const proc = "/testrpc.v1.BulkService/Echo"

	// 1. Registrar UseHTTPOptions raises server ReadMaxBytes above Connect v2's 4 MiB default,
	//    and rpckit.NewClient's DefaultClientReadMaxBytes (32 MiB) reads >4 MiB responses cleanly.
	const payloadSize = (4 << 20) + 64*1024
	largePayload := strings.Repeat("a", payloadSize)

	regLarge := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	regLarge.UseHTTPOptions(connecthttp.WithReadMaxBytes(8 << 20))
	rtLarge := httpkit.NewRouter()
	regLarge.MountRouter(rtLarge, sd, func(srv *connect.Server) {
		registerUnaryString(srv, proc, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String(req.GetValue()), nil
		})
	})
	srvLarge := httptest.NewTestServer(t, rtLarge)
	srvLarge.Start()

	cli := rpckit.NewClient(srvLarge.Client(), srvLarge.URL)
	got, err := callUnaryString(t.Context(), cli, proc, largePayload)
	if err != nil || len(got.GetValue()) != payloadSize {
		t.Fatalf("large >4MiB RPC = (len=%d, %v), want len=%d", len(got.GetValue()), err, payloadSize)
	}

	// 2. Caller connecthttp.WithReadMaxBytes overrides rpckit.DefaultClientReadMaxBytes on the client.
	tightCli := rpckit.NewClient(srvLarge.Client(), srvLarge.URL, connecthttp.WithReadMaxBytes(1024))
	if _, tightErr := callUnaryString(t.Context(), tightCli, proc, largePayload); connect.CodeOf(tightErr) != connect.CodeResourceExhausted {
		t.Fatalf("tight client ReadMaxBytes code = %v, want resource_exhausted (%v)", connect.CodeOf(tightErr), tightErr)
	}

	// 3. Per-mount httpOpts override registrar UseHTTPOptions on the server.
	regOverride := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	regOverride.UseHTTPOptions(connecthttp.WithReadMaxBytes(8 << 20))
	rtOverride := httpkit.NewRouter()
	regOverride.MountRouter(rtOverride, sd, func(srv *connect.Server) {
		registerUnaryString(srv, proc, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return req, nil
		})
	}, connecthttp.WithReadMaxBytes(32))
	srvOverride := httptest.NewTestServer(t, rtOverride)
	srvOverride.Start()

	overrideCli := rpckit.NewClient(srvOverride.Client(), srvOverride.URL)
	if _, ovErr := callUnaryString(t.Context(), overrideCli, proc, strings.Repeat("b", 128)); connect.CodeOf(ovErr) != connect.CodeResourceExhausted {
		t.Fatalf("per-mount ReadMaxBytes override code = %v, want resource_exhausted (%v)", connect.CodeOf(ovErr), ovErr)
	}
}

func TestInternalClientRequestIDAndServerTraceIDCorrelation(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "internalrpc.v1",
		Name:    "CorrelationService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
		Methods: []rpckittest.MethodSpec{
			{Name: "Ping", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED}},
		},
	})
	const proc = "/internalrpc.v1.CorrelationService/Ping"

	// Exercise export-free NeverSample local TracerProvider to verify non-recording valid spans
	// still propagate W3C TraceID into X-Trace-Id response headers and WideEvent logs (including early rejects).
	localTP := sdktrace.NewTracerProvider(sdktrace.WithSampler(telemetry.NewSuppressionSampler(sdktrace.NeverSample())))
	t.Cleanup(func() { _ = localTP.Shutdown(context.WithoutCancel(t.Context())) })

	otelSrv, err := rpckit.NewOTelInterceptor(
		true,
		otelconnect.WithTracerProvider(localTP),
		otelconnect.WithPropagator(propagation.TraceContext{}),
	)
	if err != nil {
		t.Fatalf("NewOTelInterceptor: %v", err)
	}

	secret := config.NewSecret("internal-corr-secret")
	var gotServerReqID string
	var gotServerTraceID string
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.SetOTelInterceptor(otelSrv)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(secret))
	router := httpkit.NewRouter()
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		registerUnaryString(srv, proc, func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			gotServerReqID = telemetry.RequestIDFromContext(ctx)
			gotServerTraceID = trace.SpanContextFromContext(ctx).TraceID().String()
			return wrapperspb.String("pong:" + req.GetValue()), nil
		})
	})

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	srv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(router, logger))
	srv.Start()

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = secret
	cliInt := rpckit.NewClientInterceptor(
		cliCfg,
		otelconnect.WithTracerProvider(localTP),
		otelconnect.WithPropagator(propagation.TraceContext{}),
	)
	cli := rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{cliInt})

	wantReqID := telemetry.NewRequestID().String()
	parentCtx, parentSpan := localTP.Tracer("caller").Start(telemetry.WithRequestID(t.Context(), wantReqID), "edge_call")
	wantTraceID := parentSpan.SpanContext().TraceID().String()
	callCtx, callInfo := connect.NewClientContext(parentCtx)
	resp, callErr := callUnaryString(callCtx, cli, proc, "hello")
	parentSpan.End()
	if callErr != nil || resp.GetValue() != "pong:hello" {
		t.Fatalf("Ping = (%v, %v), want pong:hello", resp, callErr)
	}
	if gotServerReqID != wantReqID {
		t.Fatalf("server RequestID = %q, want propagated %q", gotServerReqID, wantReqID)
	}
	if gotServerTraceID != wantTraceID {
		t.Fatalf("server TraceID = %q, want inherited %q", gotServerTraceID, wantTraceID)
	}
	if gotHdr := callInfo.ResponseHeader().Get(httpkit.HeaderTraceID); gotHdr != wantTraceID {
		t.Fatalf("internal response X-Trace-Id = %q, want %q", gotHdr, wantTraceID)
	}

	// Verify early rejection (bad internal token) still emits X-Trace-Id header and WideEvent trace_id/span_id.
	logBuf.Reset()
	badCfg := cliCfg
	badCfg.SharedSecret = config.NewSecret("wrong-secret")
	badCli := rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{
		rpckit.NewClientInterceptor(
			badCfg,
			otelconnect.WithTracerProvider(localTP),
			otelconnect.WithPropagator(propagation.TraceContext{}),
		),
	})
	rejCtx, rejInfo := connect.NewClientContext(telemetry.WithRequestID(t.Context(), wantReqID))
	if _, rejErr := callUnaryString(rejCtx, badCli, proc, "blocked"); connect.CodeOf(rejErr) != connect.CodeUnauthenticated {
		t.Fatalf("bad token code = %v, want unauthenticated", connect.CodeOf(rejErr))
	}
	rejTraceHdr := rejInfo.ResponseHeader().Get(httpkit.HeaderTraceID)
	if len(rejTraceHdr) != 32 {
		t.Fatalf("early-rejected internal response X-Trace-Id = %q, want valid 32-hex trace ID", rejTraceHdr)
	}
	if !strings.Contains(logBuf.String(), `"trace_id":"`+rejTraceHdr+`"`) || !strings.Contains(logBuf.String(), `"span_id":"`) {
		t.Fatalf("early-rejected internal WideEvent missing trace_id/span_id: %s", logBuf.String())
	}
}

func TestMetricsOnlyOTelInterceptorPreservesNeverSampledValidSpanContext(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "OffModeSpanService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{Name: "Fail", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
		},
	})
	const proc = "/testrpc.v1.OffModeSpanService/Fail"

	localTP := sdktrace.NewTracerProvider(sdktrace.WithSampler(telemetry.NewSuppressionSampler(sdktrace.NeverSample())))
	t.Cleanup(func() { _ = localTP.Shutdown(context.WithoutCancel(t.Context())) })

	otelInt, err := rpckit.NewMetricsOnlyOTelInterceptor()
	if err != nil {
		t.Fatalf("NewMetricsOnlyOTelInterceptor: %v", err)
	}

	var handlerTraceID string
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.SetOTelInterceptor(otelInt)
	rt := httpkit.NewRouter()
	reg.MountRouter(rt, sd, func(srv *connect.Server) {
		registerUnaryString(srv, proc, func(ctx context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			sc := trace.SpanContextFromContext(ctx)
			if !sc.IsValid() {
				return nil, errors.New("expected valid non-recording SpanContext in off-mode")
			}
			handlerTraceID = sc.TraceID().String()
			return nil, apperr.New(apperr.KindInvalidInput, "test.bad_input", "bad input")
		})
	})

	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		rt,
		httpkit.DefaultEdgeConfig(),
		nil,
		nil,
		otelhttp.WithTracerProvider(localTP),
	))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)
	callCtx, callInfo := connect.NewClientContext(t.Context())
	_, callErr := callUnaryString(callCtx, cli, proc, "x")
	if connect.CodeOf(callErr) != connect.CodeInvalidArgument {
		t.Fatalf("Fail code = %v, want invalid_argument (%v)", connect.CodeOf(callErr), callErr)
	}
	hdrTraceID := callInfo.ResponseHeader().Get(httpkit.HeaderTraceID)
	ed, ok := rpckit.ExtractErrorDetail(callErr)
	if !ok || len(hdrTraceID) != 32 || handlerTraceID != hdrTraceID || ed.GetTraceId() != hdrTraceID {
		t.Fatalf("expected NeverSample off-mode TraceID consistency: hdr=%q handler=%q detail=%q ok=%v", hdrTraceID, handlerTraceID, ed.GetTraceId(), ok)
	}
}

func TestToConnectErrorEnrichesAndRewritesExistingErrorDetailOnWire(t *testing.T) {
	t.Parallel()

	localTP := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
	t.Cleanup(func() { _ = localTP.Shutdown(context.WithoutCancel(t.Context())) })

	wantReqID := telemetry.NewRequestID().String()
	spanCtx, span := localTP.Tracer("test").Start(telemetry.WithRequestID(t.Context(), wantReqID), "enrich_test")
	defer span.End()
	wantTraceID := span.SpanContext().TraceID().String()

	partialDetail, err := connectproto.NewErrorDetail(&commonv1.ErrorDetail{
		Code:      "iam.partial_error",
		Retryable: true,
	})
	if err != nil {
		t.Fatalf("NewErrorDetail(partial): %v", err)
	}
	extraDetail, err := connectproto.NewErrorDetail(wrapperspb.String("preserve-me"))
	if err != nil {
		t.Fatalf("NewErrorDetail(extra): %v", err)
	}
	cause := errors.New("root cause")
	orig := connect.NewError(connect.CodeFailedPrecondition, "precondition failed").
		WithCause(cause).
		WithDetail(partialDetail).
		WithDetail(extraDetail)

	enriched := rpckit.ToConnectError(spanCtx, orig)
	ed, ok := rpckit.ExtractErrorDetail(enriched)
	if !ok {
		t.Fatal("expected ErrorDetail on enriched connect error")
	}
	if ed.GetCode() != "iam.partial_error" ||
		!ed.GetRetryable() ||
		ed.GetRequestId() != wantReqID ||
		ed.GetTraceId() != wantTraceID ||
		ed.GetKind() != apperr.KindPrecondition.String() ||
		ed.GetHttpStatus() != int32(apperr.KindPrecondition.HTTPStatus()) {
		t.Fatalf("enriched ErrorDetail mismatch: %+v (want req=%s trace=%s)", ed, wantReqID, wantTraceID)
	}
	if !errors.Is(enriched, cause) {
		t.Fatalf("expected enriched connect error to preserve cause %v", cause)
	}
	ce, ok := errors.AsType[*connect.Error](enriched)
	if !ok || len(ce.Details()) != 2 {
		t.Fatalf("expected 2 details preserved (enriched ErrorDetail + extra detail), got %d", len(ce.Details()))
	}
}

func TestToConnectErrorSanitizesBareInternalErrorAndPreservesExistingDetailKind(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)

	wantReqID := telemetry.NewRequestID().String()
	spanCtx, span := prov.TracerProvider.Tracer("test").Start(telemetry.WithRequestID(t.Context(), wantReqID), "bare_internal")
	weCtx, we := telemetry.NewWideEvent(spanCtx)

	// 1. Bare CodeInternal *connect.Error without Unwrap() must sanitize client message and capture telemetry.
	rawInternal := connect.NewError(connect.CodeInternal, "pq: sensitive db password leaked")
	sanitized := rpckit.ToConnectError(weCtx, rawInternal)
	span.End()

	ce, ok := errors.AsType[*connect.Error](sanitized)
	if !ok {
		t.Fatalf("expected *connect.Error, got %T", sanitized)
	}
	if ce.Message() != "internal server error" || strings.Contains(ce.Message(), "sensitive") {
		t.Fatalf("bare CodeInternal connect error leaked message: %q", ce.Message())
	}
	ed, ok := rpckit.ExtractErrorDetail(sanitized)
	if !ok || ed.GetCode() != "rpc.internal" || ed.GetRequestId() != wantReqID {
		t.Fatalf("unexpected bare CodeInternal ErrorDetail: ok=%v detail=%+v", ok, ed)
	}
	attrs, _ := we.Snapshot()
	internalVal, _ := attrs["internal_error"].(string)
	if attrs["error_kind"] != apperr.KindInternal.String() || !strings.Contains(internalVal, "sensitive db password") {
		t.Fatalf("WideEvent missing internal telemetry: %+v", attrs)
	}
	events := sink.Events()
	if len(events) != 1 || events[0].Tags[telemetry.AttrRequestID] != wantReqID || !strings.Contains(events[0].Message, "sensitive db password") {
		t.Fatalf("expected non-empty error tracking capture for bare CodeInternal, got %+v", events)
	}

	// 2. Existing ErrorDetail with KindSoftLocked / KindRateLimited preserves its specific Kind on telemetry.
	for _, tc := range []struct {
		name string
		code connect.Code
		kind apperr.Kind
		errC string
	}{
		{name: "soft_locked", code: connect.CodePermissionDenied, kind: apperr.KindSoftLocked, errC: "tenant.soft_locked"},
		{name: "rate_limited", code: connect.CodeResourceExhausted, kind: apperr.KindRateLimited, errC: "iam.rate_limited"},
	} {
		ctx2, we2 := telemetry.NewWideEvent(telemetry.WithRequestID(t.Context(), wantReqID))
		det, err := connectproto.NewErrorDetail(&commonv1.ErrorDetail{
			Code:       tc.errC,
			Kind:       tc.kind.String(),
			HttpStatus: int32(tc.kind.HTTPStatus()),
		})
		if err != nil {
			t.Fatal(err)
		}
		orig := connect.NewError(tc.code, "restricted").WithDetail(det)
		_ = rpckit.ToConnectError(ctx2, orig)
		var buf bytes.Buffer
		we2.Emit(ctx2, telemetry.NewLogger(&buf, slog.LevelInfo), "http_request", http.StatusOK, time.Millisecond)
		var emitted map[string]any
		if uErr := json.Unmarshal(buf.Bytes(), &emitted); uErr != nil {
			t.Fatalf("%s: unmarshal WideEvent: %v (%s)", tc.name, uErr, buf.String())
		}
		if emitted["error_kind"] != tc.kind.String() || emitted["error_http_status"] != float64(tc.kind.HTTPStatus()) {
			t.Fatalf("%s: WideEvent overwrote existing ErrorDetail kind/status: %s", tc.name, buf.String())
		}
	}
}

func TestCaptchaRuleValidationAndInterceptorEnforcement(t *testing.T) {
	t.Parallel()

	t.Run("rejects_invalid_and_duplicate_captcha_annotations", func(t *testing.T) {
		t.Parallel()

		badCustomerSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadCaptchaCustomerService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			Methods: []rpckittest.MethodSpec{
				{
					Name: "MachineAccountWithCaptcha",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
						AllowMachine: true,
						Permission:   "iam:self:write",
					},
					Captcha: &commonv1.CaptchaRule{Action: "bad_machine_account"},
				},
				{
					Name: "MachineTenantWithCaptcha",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
						AllowMachine: true,
						Permission:   "iam:tenant:write",
					},
					Captcha: &commonv1.CaptchaRule{Action: "bad_machine_tenant"},
				},
				{
					Name:            "ServerStreamWithCaptcha",
					Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha:         &commonv1.CaptchaRule{Action: "bad_server_stream"},
					ServerStreaming: true,
				},
				{
					Name:            "ClientStreamWithCaptcha",
					Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha:         &commonv1.CaptchaRule{Action: "bad_client_stream"},
					ClientStreaming: true,
				},
				{
					Name:    "EmptyAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{},
				},
				{
					Name:    "WhitespaceAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: " send_otp "},
				},
				{
					Name:    "InvalidSyntaxAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "Bad-Action"},
				},
				{
					Name:    "UniqueOne",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "dup_action"},
				},
				{
					Name:    "DuplicateInSameService",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "dup_action"},
				},
			},
		})
		secondCustomerSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "SecondCaptchaCustomerService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			Methods: []rpckittest.MethodSpec{
				{
					Name: "DuplicateAcrossService",
					Auth: &commonv1.MethodAuthRule{
						Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
					},
					Captcha: &commonv1.CaptchaRule{Action: "dup_action"},
				},
			},
		})

		custReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		custReg.Mount(nil, badCustomerSD, nil)
		custReg.Mount(nil, secondCustomerSD, nil)
		joined, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](custReg.ValidateAllAnnotated())
		if !ok || len(joined.Unwrap()) != 9 {
			t.Fatalf("expected 9 customer captcha validation errors, got %v", custReg.ValidateAllAnnotated())
		}

		staffSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadCaptchaStaffService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
			Methods: []rpckittest.MethodSpec{
				{
					Name:    "StaffPublicWithCaptcha",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "staff_login"},
				},
			},
		})
		staffReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
		staffReg.Mount(nil, staffSD, nil)
		if staffReg.ValidateAllAnnotated() == nil {
			t.Fatal("expected PLANE_STAFF captcha annotation to fail validation")
		}

		internalSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "BadCaptchaInternalService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			Methods: []rpckittest.MethodSpec{
				{
					Name:    "InternalWithCaptcha",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
					Captcha: &commonv1.CaptchaRule{Action: "internal_sync"},
				},
			},
		})
		internalReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
		internalReg.Mount(nil, internalSD, nil)
		if internalReg.ValidateAllAnnotated() == nil {
			t.Fatal("expected PLANE_INTERNAL captcha annotation to fail validation")
		}
	})

	t.Run("enforces_headers_metadata_auth_order_and_connect_error_translation", func(t *testing.T) {
		t.Parallel()

		sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "testrpc.v1",
			Name:    "CaptchaService",
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			Methods: []rpckittest.MethodSpec{
				{
					Name: "UnprotectedPublic",
					Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				},
				{
					Name:    "ProtectedSubmit",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "protected_submit"},
				},
				{
					Name: "ProtectedAuthenticatedOp",
					Auth: &commonv1.MethodAuthRule{
						Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
					},
					Captcha: &commonv1.CaptchaRule{Action: "protected_account_op"},
				},
			},
		})

		verifier := &stubCaptchaVerifier{}
		reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		reg.SetCaptchaVerifier(verifier)

		const prefix = "/testrpc.v1.CaptchaService/"
		var executed int
		rt := httpkit.NewRouter()
		reg.MountRouter(rt, sd, func(srv *connect.Server) {
			registerUnaryString(srv, prefix+"UnprotectedPublic", func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				executed++
				return wrapperspb.String("open:" + req.GetValue()), nil
			})
			registerUnaryString(srv, prefix+"ProtectedSubmit", func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				executed++
				return wrapperspb.String("ok:" + req.GetValue()), nil
			})
			registerUnaryString(srv, prefix+"ProtectedAuthenticatedOp", func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				executed++
				return wrapperspb.String("authed:" + req.GetValue()), nil
			})
		})
		if err := reg.ValidateAllAnnotated(); err != nil {
			t.Fatalf("ValidateAllAnnotated: %v", err)
		}

		// Verify extracted rule and procedure metadata carry CaptchaAction for both public and authenticated procedures.
		if rule, ok := reg.RuleForProcedure(prefix + "ProtectedSubmit"); !ok || rule.CaptchaAction != "protected_submit" {
			t.Fatalf("RuleForProcedure(ProtectedSubmit) = (%+v, %v)", rule, ok)
		}
		if rule, ok := reg.RuleForProcedure(prefix + "ProtectedAuthenticatedOp"); !ok || rule.CaptchaAction != "protected_account_op" {
			t.Fatalf("RuleForProcedure(ProtectedAuthenticatedOp) = (%+v, %v)", rule, ok)
		}
		var sawProtectedMeta bool
		for _, meta := range reg.Procedures() {
			if meta.Procedure == prefix+"ProtectedSubmit" && meta.CaptchaAction == "protected_submit" && meta.Annotated {
				sawProtectedMeta = true
			}
		}
		if !sawProtectedMeta {
			t.Fatalf("expected ProcedureMeta with CaptchaAction=protected_submit, got %+v", reg.Procedures())
		}

		authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == "tok_customer_session" {
				return authctx.AuthContext{
					Plane:          authctx.PlaneCustomer,
					CredentialKind: authctx.CredentialSession,
					ActorID:        uuid.NewV7(),
				}, nil
			}
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		})
		edgeCfg := httpkit.DefaultEdgeConfig()
		edgeCfg.TrustedProxyCIDRs = []string{"127.0.0.1/32", "::1/128"}
		srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(rt, edgeCfg, authn, nil))
		srv.Start()
		cli := rpckit.NewClient(srv.Client(), srv.URL)

		// 1. Unprotected procedure bypasses captcha verifier completely.
		res, err := callUnaryString(t.Context(), cli, prefix+"UnprotectedPublic", "hi")
		if err != nil || res.GetValue() != "open:hi" {
			t.Fatalf("UnprotectedPublic = (%v, %v)", res, err)
		}
		if len(verifier.calls) != 0 {
			t.Fatalf("expected 0 verifier calls on unprotected procedure, got %+v", verifier.calls)
		}

		// 2. Protected procedure forwards headers, client IP, and host to verifier and allows handler when valid.
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderCaptchaProvider, " provider_primary ")
		info.RequestHeader().Set(httpkit.HeaderCaptchaToken, " tok-123 ")
		info.RequestHeader().Set(httpkit.HeaderForwardedFor, "203.0.113.77")
		info.RequestHeader().Set(httpkit.HeaderForwardedHost, "App.Example.COM:443")
		res, err = callUnaryString(ctx, cli, prefix+"ProtectedSubmit", "go")
		if err != nil || res.GetValue() != "ok:go" {
			t.Fatalf("ProtectedSubmit = (%v, %v)", res, err)
		}
		if len(verifier.calls) != 1 {
			t.Fatalf("expected 1 verifier call, got %d", len(verifier.calls))
		}
		gotCall := verifier.calls[0]
		if gotCall.Provider != "provider_primary" ||
			gotCall.Token != "tok-123" ||
			gotCall.Action != "protected_submit" ||
			gotCall.ClientIP != "203.0.113.77" ||
			gotCall.Hostname != "app.example.com" {
			t.Fatalf("unexpected verifier call args: %+v", gotCall)
		}

		// 3. Verifier apperr translates to ConnectError with ErrorDetail and prevents handler execution.
		prevExecuted := executed
		verifier.err = apperr.New(apperr.KindDependency, "captcha.provider_unavailable", "captcha provider unavailable").WithRetryable(true)
		_, err = callUnaryString(t.Context(), cli, prefix+"ProtectedSubmit", "blocked")
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("expected CodeUnavailable, got %v (%v)", connect.CodeOf(err), err)
		}
		ed, hasDetail := rpckit.ExtractErrorDetail(err)
		if !hasDetail || ed.GetCode() != "captcha.provider_unavailable" || !ed.GetRetryable() {
			t.Fatalf("unexpected ErrorDetail: ok=%v detail=%+v", hasDetail, ed)
		}
		if executed != prevExecuted {
			t.Fatal("handler MUST NOT execute when captcha verification fails")
		}

		// 4. Authenticated procedure with captcha enforces AuthInterceptor BEFORE CaptchaInterceptor.
		callsBeforeAuth := len(verifier.calls)
		verifier.err = apperr.New(apperr.KindPermissionDenied, "captcha.challenge_required", "captcha required")
		_, unauthErr := callUnaryString(t.Context(), cli, prefix+"ProtectedAuthenticatedOp", "unauth")
		if connect.CodeOf(unauthErr) != connect.CodeUnauthenticated {
			t.Fatalf("unauthenticated call on captcha-protected required RPC code = %v, want unauthenticated (%v)", connect.CodeOf(unauthErr), unauthErr)
		}
		if len(verifier.calls) != callsBeforeAuth {
			t.Fatalf("unauthenticated call must fail auth BEFORE invoking captcha verifier; got %d new verifier calls", len(verifier.calls)-callsBeforeAuth)
		}

		// Authenticated caller without valid captcha fails with captcha.challenge_required after auth passes.
		ctxAuthFail, infoAuthFail := connect.NewClientContext(t.Context())
		infoAuthFail.RequestHeader().Set("Authorization", "Bearer tok_customer_session")
		_, authCaptchaErr := callUnaryString(ctxAuthFail, cli, prefix+"ProtectedAuthenticatedOp", "need_captcha")
		if connect.CodeOf(authCaptchaErr) != connect.CodePermissionDenied {
			t.Fatalf("authenticated call failing captcha code = %v, want permission_denied (%v)", connect.CodeOf(authCaptchaErr), authCaptchaErr)
		}
		if edAuth, okAuth := rpckit.ExtractErrorDetail(authCaptchaErr); !okAuth || edAuth.GetCode() != "captcha.challenge_required" {
			t.Fatalf("unexpected ErrorDetail on authenticated captcha rejection: ok=%v detail=%+v", okAuth, edAuth)
		}
		if executed != prevExecuted {
			t.Fatal("authenticated handler MUST NOT execute when captcha verification fails")
		}

		// Authenticated caller with valid captcha passes both AuthInterceptor and CaptchaInterceptor.
		verifier.err = nil
		ctxAuthOK, infoAuthOK := connect.NewClientContext(t.Context())
		infoAuthOK.RequestHeader().Set("Authorization", "Bearer tok_customer_session")
		infoAuthOK.RequestHeader().Set(httpkit.HeaderCaptchaProvider, "provider_primary")
		infoAuthOK.RequestHeader().Set(httpkit.HeaderCaptchaToken, "tok-auth-ok")
		authRes, authOK := callUnaryString(ctxAuthOK, cli, prefix+"ProtectedAuthenticatedOp", "done")
		if authOK != nil || authRes.GetValue() != "authed:done" {
			t.Fatalf("ProtectedAuthenticatedOp with valid session + captcha = (%v, %v), want (authed:done, nil)", authRes, authOK)
		}
		if last := verifier.calls[len(verifier.calls)-1]; last.Action != "protected_account_op" || last.Token != "tok-auth-ok" {
			t.Fatalf("unexpected verifier call for authenticated op: %+v", last)
		}

		// 5. SetCaptchaVerifier panics on nil registrar, nil verifier, or non-customer plane (never silent fail-open).
		assertPanics := func(name string, fn func()) {
			t.Helper()
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic, got none", name)
				}
			}()
			fn()
		}
		var nilReg *rpckit.ServiceRegistrar
		assertPanics("nil registrar", func() { nilReg.SetCaptchaVerifier(verifier) })
		assertPanics("nil verifier", func() { reg.SetCaptchaVerifier(nil) })
		assertPanics("staff plane", func() { rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF).SetCaptchaVerifier(verifier) })
		assertPanics("internal plane", func() { rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL).SetCaptchaVerifier(verifier) })

		// 6. Malformed/duplicate/oversized captcha headers fail locally with 403 captcha.challenge_invalid and zero verifier calls.
		malformedCases := []struct {
			name  string
			apply func(h *connect.Header)
		}{
			{
				name: "duplicate provider header",
				apply: func(h *connect.Header) {
					h.Add(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Add(httpkit.HeaderCaptchaProvider, "provider_backup")
					h.Set(httpkit.HeaderCaptchaToken, "tok-ok")
				},
			},
			{
				name: "duplicate token header",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Add(httpkit.HeaderCaptchaToken, "tok-1")
					h.Add(httpkit.HeaderCaptchaToken, "tok-2")
				},
			},
			{
				name: "oversized provider header",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, strings.Repeat("p", 65))
					h.Set(httpkit.HeaderCaptchaToken, "tok-ok")
				},
			},
			{
				name: "oversized token header",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Set(httpkit.HeaderCaptchaToken, strings.Repeat("t", 4097))
				},
			},
			{
				name: "invalid UTF-8 token",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Set(httpkit.HeaderCaptchaToken, string([]byte{'t', 0xff, 'k'}))
				},
			},
			{
				name: "tab control character in token",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Set(httpkit.HeaderCaptchaToken, "tok\tbad")
				},
			},
			{
				name: "embedded space in token",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider_primary")
					h.Set(httpkit.HeaderCaptchaToken, "tok bad")
				},
			},
			{
				name: "bidi format rune in provider",
				apply: func(h *connect.Header) {
					h.Set(httpkit.HeaderCaptchaProvider, "provider\u202eprimary")
					h.Set(httpkit.HeaderCaptchaToken, "tok-ok")
				},
			},
		}
		verifier.err = nil
		for _, tc := range malformedCases {
			callsBefore := len(verifier.calls)
			badCtx, badInfo := connect.NewClientContext(t.Context())
			tc.apply(badInfo.RequestHeader())
			_, badErr := callUnaryString(badCtx, cli, prefix+"ProtectedSubmit", "bad")
			if connect.CodeOf(badErr) != connect.CodePermissionDenied {
				t.Fatalf("%s: code = %v, want permission_denied (%v)", tc.name, connect.CodeOf(badErr), badErr)
			}
			if edBad, okBad := rpckit.ExtractErrorDetail(badErr); !okBad || edBad.GetCode() != "captcha.challenge_invalid" {
				t.Fatalf("%s: ErrorDetail = (%+v, %v), want captcha.challenge_invalid", tc.name, edBad, okBad)
			}
			if len(verifier.calls) != callsBefore {
				t.Fatalf("%s: verifier must not be invoked on malformed header", tc.name)
			}
		}

		// 7. Single-use token header is scrubbed before reaching downstream RPC handler.
		scrubReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		scrubVerifier := &stubCaptchaVerifier{}
		scrubReg.SetCaptchaVerifier(scrubVerifier)
		var handlerSawToken string
		scrubRT := httpkit.NewRouter()
		scrubReg.MountRouter(scrubRT, sd, func(s *connect.Server) {
			registerUnaryString(s, prefix+"ProtectedSubmit", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				if info, hasInfo := connect.CallInfoForServerContext(ctx); hasInfo {
					handlerSawToken = info.RequestHeader().Get(httpkit.HeaderCaptchaToken)
				}
				return wrapperspb.String("scrubbed:" + req.GetValue()), nil
			})
			registerUnaryString(s, prefix+"ProtectedAuthenticatedOp", func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				return wrapperspb.String("authed:" + req.GetValue()), nil
			})
		})
		if err := scrubReg.ValidateAllAnnotated(); err != nil {
			t.Fatalf("scrubReg.ValidateAllAnnotated: %v", err)
		}
		scrubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(scrubRT, httpkit.DefaultEdgeConfig(), authn, nil))
		scrubSrv.Start()
		scrubCli := rpckit.NewClient(scrubSrv.Client(), scrubSrv.URL)

		// Built-in complete-mediation auth executes BEFORE captcha by construction.
		_, autoOrderErr := callUnaryString(t.Context(), scrubCli, prefix+"ProtectedAuthenticatedOp", "unauth")
		if connect.CodeOf(autoOrderErr) != connect.CodeUnauthenticated {
			t.Fatalf("built-in auth before captcha: code = %v, want unauthenticated (%v)", connect.CodeOf(autoOrderErr), autoOrderErr)
		}
		if len(scrubVerifier.calls) != 0 {
			t.Fatalf("built-in auth must reject anonymous call before captcha verifier; got %d calls", len(scrubVerifier.calls))
		}

		ctxScrub, infoScrub := connect.NewClientContext(t.Context())
		infoScrub.RequestHeader().Set(httpkit.HeaderCaptchaProvider, "provider_primary")
		infoScrub.RequestHeader().Set(httpkit.HeaderCaptchaToken, "one-time-secret-token")
		if _, scrubErr := callUnaryString(ctxScrub, scrubCli, prefix+"ProtectedSubmit", "ok"); scrubErr != nil {
			t.Fatalf("ProtectedSubmit scrub test failed: %v", scrubErr)
		}
		if handlerSawToken != "" {
			t.Fatalf("downstream handler observed X-Memoh-Captcha-Token = %q, want empty scrubbed header", handlerSawToken)
		}

		// 8. Non-unary spec fails closed inside the built-in captcha interceptor.
		interceptors := scrubReg.ServerInterceptors()
		captchaIC := interceptors[len(interceptors)-1]
		streamErr := captchaIC(func(context.Context, connect.Spec, connect.ServerStream) error {
			t.Fatal("next must not be called for streaming captcha spec")
			return nil
		})(t.Context(), connect.Spec{Procedure: prefix + "ProtectedSubmit", StreamType: connect.StreamTypeBidi}, nil)
		if connect.CodeOf(streamErr) != connect.CodePermissionDenied {
			t.Fatalf("non-unary captcha spec code = %v, want permission_denied (%v)", connect.CodeOf(streamErr), streamErr)
		}
	})
}

func (s *stubRPCSessionAuth) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	raw := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
	if raw == "" {
		return httpkit.AuthResult{Context: authctx.AuthContext{Plane: authctx.PlaneAnonymous}}, nil
	}
	ac, ok := s.tokens[raw]
	if !ok {
		return httpkit.AuthResult{}, apperr.New(apperr.KindUnauthenticated, "auth.bad_token", "invalid token")
	}
	return httpkit.AuthResult{
		Context: ac,
		Activity: func(context.Context) (httpkit.SessionActivityOutcome, error) {
			s.recordCalls++
			return httpkit.SessionActivityOutcome{
				Cookies: s.cookies,
				Renewed: s.renewed,
			}, nil
		},
	}, nil
}

func TestAuthInterceptorSessionActivityAndSkipSessionRenewal(t *testing.T) {
	t.Parallel()

	const (
		custCookieName  = "__Host-memoh_sid"
		staffCookieName = "__Host-staff_sid"
		custPrefix      = "/testrpc.v1.SessionActivityService/"
		staffPrefix     = "/testrpc.v1.StaffSessionActivityService/"
	)

	custSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "SessionActivityService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "PublicPing",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
			{
				Name: "ActiveOp",
				Auth: &commonv1.MethodAuthRule{
					Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
				},
			},
			{
				Name: "PassiveOp",
				Auth: &commonv1.MethodAuthRule{
					Auth:               commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope:              commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
					SkipSessionRenewal: true,
				},
			},
			{
				Name: "ActiveStream",
				Auth: &commonv1.MethodAuthRule{
					Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
				},
				ServerStreaming: true,
			},
		},
	})

	staffSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "StaffSessionActivityService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "StaffActive",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
			},
			{
				Name: "StaffLogout",
				Auth: &commonv1.MethodAuthRule{
					Auth:               commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					SkipSessionRenewal: true,
				},
			},
		},
	})

	custReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	custRT := httpkit.NewRouter()
	custReg.MountRouter(custRT, custSD, func(srv *connect.Server) {
		registerUnaryString(srv, custPrefix+"PublicPing", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			httpkit.ArmSessionActivity(ctx)
			return wrapperspb.String("pub:" + req.GetValue()), nil
		})
		registerUnaryString(srv, custPrefix+"ActiveOp", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			httpkit.ArmSessionActivity(ctx)
			switch req.GetValue() {
			case "unauthenticated":
				return nil, apperr.New(apperr.KindUnauthenticated, "demo.unauth", "unauth")
			case "forbidden":
				return nil, apperr.New(apperr.KindPermissionDenied, "demo.denied", "denied")
			case "internal":
				return nil, apperr.New(apperr.KindInternal, "demo.boom", "boom")
			case "canceled":
				return nil, context.Canceled
			case "invalid":
				return nil, apperr.New(apperr.KindInvalidInput, "demo.bad_input", "bad input")
			case "panic":
				panic("simulated handler panic")
			case "public_cache":
				if info, ok := connect.CallInfoForServerContext(ctx); ok {
					info.ResponseHeader().Set(httpkit.HeaderCacheControl, "public, max-age=300")
				}
				return wrapperspb.String("cached"), nil
			case "clear_cookie":
				if info, ok := connect.CallInfoForServerContext(ctx); ok {
					ck := &http.Cookie{Name: custCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
					info.ResponseHeader().Add(httpkit.HeaderSetCookie, ck.String())
				}
				return wrapperspb.String("cleared"), nil
			default:
				return wrapperspb.String("ok:" + req.GetValue()), nil
			}
		})
		registerUnaryString(srv, custPrefix+"PassiveOp", func(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			httpkit.ArmSessionActivity(ctx)
			return wrapperspb.String("passive:" + req.GetValue()), nil
		})
		registerServerStreamString(srv, custPrefix+"ActiveStream", func(ctx context.Context, req *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			httpkit.ArmSessionActivity(ctx)
			return send(wrapperspb.String("stream:" + req.GetValue()))
		})
	})

	staffReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
	staffRT := httpkit.NewRouter()
	staffReg.MountRouter(staffRT, staffSD, func(srv *connect.Server) {
		registerUnaryString(srv, staffPrefix+"StaffActive", func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("staff:" + req.GetValue()), nil
		})
		registerUnaryString(srv, staffPrefix+"StaffLogout", func(ctx context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			httpkit.ArmSessionActivity(ctx)
			return wrapperspb.String("bye"), nil
		})
	})

	if err := custReg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("custReg.ValidateAllAnnotated: %v", err)
	}
	if err := staffReg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("staffReg.ValidateAllAnnotated: %v", err)
	}

	if rule, ok := custReg.RuleForProcedure(custPrefix + "PassiveOp"); !ok || !rule.SkipSessionRenewal {
		t.Fatalf("RuleForProcedure(PassiveOp) = (%+v, %v), want SkipSessionRenewal=true", rule, ok)
	}
	if rule, ok := custReg.RuleForProcedure(custPrefix + "ActiveOp"); !ok || rule.SkipSessionRenewal {
		t.Fatalf("RuleForProcedure(ActiveOp) = (%+v, %v), want SkipSessionRenewal=false", rule, ok)
	}
	var sawPassiveMeta bool
	for _, meta := range custReg.Procedures() {
		if meta.Procedure == custPrefix+"PassiveOp" && meta.SkipSessionRenewal {
			sawPassiveMeta = true
		}
	}
	if !sawPassiveMeta {
		t.Fatalf("expected ProcedureMeta for PassiveOp to expose SkipSessionRenewal=true: %+v", custReg.Procedures())
	}

	custAuth := &stubRPCSessionAuth{
		tokens: map[string]authctx.AuthContext{
			"tok_cust": {
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        uuid.NewV7(),
			},
		},
		cookies: []*http.Cookie{{
			Name:     custCookieName,
			Value:    "renewed_cust",
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		}},
		renewed: true,
	}
	staffAuth := &stubRPCSessionAuth{
		tokens: map[string]authctx.AuthContext{
			"tok_staff": {
				Plane:          authctx.PlaneStaff,
				CredentialKind: authctx.CredentialStaffSession,
				ActorID:        uuid.NewV7(),
				StaffRole:      "OPS",
			},
		},
		cookies: []*http.Cookie{{
			Name:     staffCookieName,
			Value:    "renewed_staff",
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		}},
		renewed: true,
	}

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	custSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(custRT, httpkit.DefaultEdgeConfig(), custAuth, logger))
	custSrv.Start()
	staffSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(staffRT, httpkit.DefaultEdgeConfig(), staffAuth, nil))
	staffSrv.Start()

	callUnary := func(srv *httptest.Server, proc, bearer, payload string, passive bool) (http.Header, error) {
		cli := rpckit.NewClient(srv.Client(), srv.URL)
		ctx, info := connect.NewClientContext(t.Context())
		if bearer != "" {
			info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+bearer)
		}
		if passive {
			info.RequestHeader().Set(httpkit.HeaderSessionActivity, httpkit.SessionActivityPassive)
		}
		_, err := callUnaryString(ctx, cli, proc, payload)
		hdr := make(http.Header)
		if info.ResponseHeader() != nil {
			for k, vals := range info.ResponseHeader().All() {
				for _, v := range vals {
					hdr.Add(k, v)
				}
			}
		}
		return hdr, err
	}

	// 1. Authenticated unary customer RPC records activity once and emits refreshed cookie + no-store + wide event.
	hdr, err := callUnary(custSrv, custPrefix+"ActiveOp", "tok_cust", "hi", false)
	if err != nil {
		t.Fatalf("ActiveOp err = %v", err)
	}
	if custAuth.recordCalls != 1 {
		t.Fatalf("ActiveOp recordCalls = %d, want 1", custAuth.recordCalls)
	}
	cookies := (&http.Response{Header: hdr}).Cookies()
	if len(cookies) != 1 || cookies[0].Name != custCookieName || cookies[0].Value != "renewed_cust" {
		t.Fatalf("ActiveOp cookies = %+v, want renewed_cust", cookies)
	}
	if gotCC := hdr.Get(httpkit.HeaderCacheControl); !strings.Contains(gotCC, httpkit.CacheControlNoStore) {
		t.Fatalf("ActiveOp Cache-Control = %q, want no-store", gotCC)
	}
	if !strings.Contains(logBuf.String(), `"session_renewed":true`) {
		t.Fatalf("expected session_renewed=true in WideEvent log, got: %s", logBuf.String())
	}

	// 2. SkipSessionRenewal proto option skips recording and drops recorder before handler runs.
	hdr, err = callUnary(custSrv, custPrefix+"PassiveOp", "tok_cust", "poll", false)
	if err != nil || custAuth.recordCalls != 1 || len((&http.Response{Header: hdr}).Cookies()) != 0 {
		t.Fatalf("PassiveOp err=%v calls=%d cookies=%v, want nil, 1, 0", err, custAuth.recordCalls, hdr.Values(httpkit.HeaderSetCookie))
	}

	// 3. Client passive header opts normal unary RPC out of renewal.
	hdr, err = callUnary(custSrv, custPrefix+"ActiveOp", "tok_cust", "bg", true)
	if err != nil || custAuth.recordCalls != 1 || len((&http.Response{Header: hdr}).Cookies()) != 0 {
		t.Fatalf("ActiveOp(passive) err=%v calls=%d cookies=%v, want nil, 1, 0", err, custAuth.recordCalls, hdr.Values(httpkit.HeaderSetCookie))
	}

	// 4. Public RPC, unauthorized RPC, and server-streaming RPC never record activity.
	if _, pubErr := callUnary(custSrv, custPrefix+"PublicPing", "tok_cust", "p", false); pubErr != nil {
		t.Fatalf("PublicPing err = %v", pubErr)
	}
	if _, unauthErr := callUnary(custSrv, custPrefix+"ActiveOp", "", "noauth", false); connect.CodeOf(unauthErr) != connect.CodeUnauthenticated {
		t.Fatalf("ActiveOp unauth code = %v, want unauthenticated", connect.CodeOf(unauthErr))
	}
	streamCli := rpckit.NewClient(custSrv.Client(), custSrv.URL)
	streamCtx, streamInfo := connect.NewClientContext(t.Context())
	streamInfo.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+"tok_cust")
	if items, sErr := callServerStreamString(streamCtx, streamCli, custPrefix+"ActiveStream", "s"); sErr != nil || len(items) != 1 {
		t.Fatalf("ActiveStream = (%v, %v), want 1 item", items, sErr)
	}
	if custAuth.recordCalls != 1 {
		t.Fatalf("public/unauth/streaming must not record activity: recordCalls = %d, want 1", custAuth.recordCalls)
	}

	// 5. Handler returning 401, 403, 500, panic, or Cache-Control: public must NEITHER invoke activity callback NOR emit cookies.
	for _, mode := range []string{"unauthenticated", "forbidden", "internal", "panic"} {
		beforeCalls := custAuth.recordCalls
		errHdr, callErr := callUnary(custSrv, custPrefix+"ActiveOp", "tok_cust", mode, false)
		if callErr == nil {
			t.Fatalf("ActiveOp(%s) expected error", mode)
		}
		if custAuth.recordCalls != beforeCalls {
			t.Fatalf("ActiveOp(%s) must not invoke activity callback: calls=%d, want %d", mode, custAuth.recordCalls, beforeCalls)
		}
		if len((&http.Response{Header: errHdr}).Cookies()) != 0 {
			t.Fatalf("ActiveOp(%s) must suppress cookies, got %v", mode, errHdr.Values(httpkit.HeaderSetCookie))
		}
	}
	beforePublicCalls := custAuth.recordCalls
	pubCacheHdr, pubCacheErr := callUnary(custSrv, custPrefix+"ActiveOp", "tok_cust", "public_cache", false)
	if pubCacheErr != nil {
		t.Fatalf("ActiveOp(public_cache) err = %v", pubCacheErr)
	}
	if custAuth.recordCalls != beforePublicCalls || len((&http.Response{Header: pubCacheHdr}).Cookies()) != 0 {
		t.Fatalf("ActiveOp(public_cache) must neither invoke activity nor emit cookies: calls=%d/%d cookies=%v", custAuth.recordCalls, beforePublicCalls, pubCacheHdr.Values(httpkit.HeaderSetCookie))
	}

	// 6. Handler setting same-name Set-Cookie is never clobbered by renewal cookie.
	clearHdr, err := callUnary(custSrv, custPrefix+"ActiveOp", "tok_cust", "clear_cookie", false)
	if err != nil {
		t.Fatalf("ActiveOp(clear_cookie) err = %v", err)
	}
	if custAuth.recordCalls != 2 {
		t.Fatalf("ActiveOp(clear_cookie) recordCalls = %d, want 2", custAuth.recordCalls)
	}
	clearCookies := (&http.Response{Header: clearHdr}).Cookies()
	if len(clearCookies) != 1 || clearCookies[0].Name != custCookieName || clearCookies[0].MaxAge != -1 {
		t.Fatalf("ActiveOp(clear_cookie) cookies = %+v, want single deletion cookie", clearCookies)
	}

	// 7. Staff plane: active unary RPC renews, StaffLogout with skip_session_renewal does not.
	staffHdr, err := callUnary(staffSrv, staffPrefix+"StaffActive", "tok_staff", "ok", false)
	if err != nil || staffAuth.recordCalls != 1 {
		t.Fatalf("StaffActive err=%v calls=%d, want nil, 1", err, staffAuth.recordCalls)
	}
	staffCookies := (&http.Response{Header: staffHdr}).Cookies()
	if len(staffCookies) != 1 || staffCookies[0].Name != staffCookieName || staffCookies[0].Value != "renewed_staff" {
		t.Fatalf("StaffActive cookies = %+v, want renewed_staff", staffCookies)
	}
	logoutHdr, err := callUnary(staffSrv, staffPrefix+"StaffLogout", "tok_staff", "bye", false)
	if err != nil || staffAuth.recordCalls != 1 || len((&http.Response{Header: logoutHdr}).Cookies()) != 0 {
		t.Fatalf("StaffLogout err=%v calls=%d cookies=%v, want nil, 1, 0", err, staffAuth.recordCalls, logoutHdr.Values(httpkit.HeaderSetCookie))
	}

	// 8. HTTP-200-framed gRPC-Web & gRPC unary calls must disarm armed session activity on
	// unauthenticated/forbidden/internal/canceled/panic responses while still renewing on OK and eligible 4xx.
	tlsCustSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(custRT, httpkit.DefaultEdgeConfig(), custAuth, nil))
	tlsCustSrv.EnableHTTP2 = true
	tlsCustSrv.StartTLS()

	for _, protoCase := range []struct {
		name string
		srv  *httptest.Server
		opt  connecthttp.Option
	}{
		{name: "grpc_web", srv: custSrv, opt: connecthttp.WithGRPCWeb()},
		{name: "grpc_h2", srv: tlsCustSrv, opt: connecthttp.WithGRPC()},
	} {
		t.Run(protoCase.name, func(t *testing.T) {
			cli := rpckit.NewClient(protoCase.srv.Client(), protoCase.srv.URL, protoCase.opt)
			invoke := func(payload string) (http.Header, error) {
				ctx, info := connect.NewClientContext(t.Context())
				info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+"tok_cust")
				_, callErr := callUnaryString(ctx, cli, custPrefix+"ActiveOp", payload)
				out := make(http.Header)
				if info.ResponseHeader() != nil {
					for k, vals := range info.ResponseHeader().All() {
						for _, v := range vals {
							out.Add(k, v)
						}
					}
				}
				return out, callErr
			}

			for _, mode := range []string{"unauthenticated", "forbidden", "internal", "canceled", "panic"} {
				before := custAuth.recordCalls
				hdrOut, callErr := invoke(mode)
				if callErr == nil {
					t.Fatalf("%s ActiveOp(%s) expected error", protoCase.name, mode)
				}
				if custAuth.recordCalls != before {
					t.Fatalf("%s ActiveOp(%s) must not invoke activity: calls=%d, want %d", protoCase.name, mode, custAuth.recordCalls, before)
				}
				if gotCookies := (&http.Response{Header: hdrOut}).Cookies(); len(gotCookies) != 0 {
					t.Fatalf("%s ActiveOp(%s) emitted unexpected cookies: %+v", protoCase.name, mode, gotCookies)
				}
			}

			beforeOK := custAuth.recordCalls
			okHdr, okErr := invoke("ok_grpc")
			if okErr != nil {
				t.Fatalf("%s ActiveOp(ok_grpc) err = %v", protoCase.name, okErr)
			}
			if custAuth.recordCalls != beforeOK+1 {
				t.Fatalf("%s ActiveOp(ok_grpc) calls=%d, want %d", protoCase.name, custAuth.recordCalls, beforeOK+1)
			}
			if gotCookies := (&http.Response{Header: okHdr}).Cookies(); len(gotCookies) != 1 || gotCookies[0].Name != custCookieName || gotCookies[0].Value != "renewed_cust" {
				t.Fatalf("%s ActiveOp(ok_grpc) cookies=%+v, want renewed_cust", protoCase.name, gotCookies)
			}
			if gotCC := okHdr.Get(httpkit.HeaderCacheControl); !strings.Contains(gotCC, httpkit.CacheControlNoStore) {
				t.Fatalf("%s ActiveOp(ok_grpc) Cache-Control=%q, want no-store", protoCase.name, gotCC)
			}

			beforeInvalid := custAuth.recordCalls
			invHdr, invErr := invoke("invalid")
			if connect.CodeOf(invErr) != connect.CodeInvalidArgument {
				t.Fatalf("%s ActiveOp(invalid) code=%v, want invalid_argument", protoCase.name, connect.CodeOf(invErr))
			}
			if custAuth.recordCalls != beforeInvalid+1 {
				t.Fatalf("%s ActiveOp(invalid) calls=%d, want %d", protoCase.name, custAuth.recordCalls, beforeInvalid+1)
			}
			if gotCookies := (&http.Response{Header: invHdr}).Cookies(); len(gotCookies) != 1 || gotCookies[0].Name != custCookieName {
				t.Fatalf("%s ActiveOp(invalid) cookies=%+v, want renewed_cust", protoCase.name, gotCookies)
			}
		})
	}
}
