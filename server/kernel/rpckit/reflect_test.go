package rpckit_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/grpcreflect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestServiceRegistrarRegisteredServicesSortedAndDeduplicated(t *testing.T) {
	t.Parallel()

	var nilReg *rpckit.ServiceRegistrar
	if got := nilReg.RegisteredServices(); len(got) != 0 {
		t.Fatalf("nil ServiceRegistrar.RegisteredServices() = %v, want empty", got)
	}

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)

	zebraSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "reflectdemo.v1",
		Name:    "ZebraService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{{
			Name: "Ping",
			Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
		}},
	})
	alphaSD := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "reflectdemo.v1",
		Name:    "AlphaService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{{
			Name: "Ping",
			Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
		}},
	})

	mountDummyUnary := func(sd protoreflect.ServiceDescriptor) {
		proc := "/" + string(sd.FullName()) + "/Ping"
		reg.MountRouter(router, sd, func(srv *connect.Server) {
			registerUnaryString(srv, proc, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				return wrapperspb.String(req.GetValue()), nil
			})
		})
	}

	mountDummyUnary(zebraSD)
	mountDummyUnary(alphaSD)

	// Mounting onto a separate ServeMux with the same service name deduplicates cleanly.
	extraMux := http.NewServeMux()
	reg.Mount(extraMux, alphaSD, func(srv *connect.Server) {
		registerUnaryString(srv, "/reflectdemo.v1.AlphaService/Ping", func(_ context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("ok"), nil
		})
	})

	want := []string{
		"reflectdemo.v1.AlphaService",
		"reflectdemo.v1.ZebraService",
	}
	got := reg.RegisteredServices()
	if !slices.Equal(got, want) {
		t.Fatalf("RegisteredServices() = %v, want %v", got, want)
	}
}

func TestMountReflectionDisabledReturns404(t *testing.T) {
	t.Parallel()

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "reflectdemo.v1",
		Name:    "DefaultOffService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{{
			Name: "Ping",
			Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
		}},
	})
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		registerUnaryString(srv, "/reflectdemo.v1.DefaultOffService/Ping", func(_ context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("pong"), nil
		})
	})

	// Do NOT call MountReflection — reflection must stay fail-closed (404).
	srv := httptest.NewTestServer(t, router)
	srv.EnableHTTP2 = true

	for _, path := range []string{
		"/" + grpcreflect.ReflectV1ServiceName + "/ServerReflectionInfo",
		"/" + grpcreflect.ReflectV1AlphaServiceName + "/ServerReflectionInfo",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com"+path, nil)
		if err != nil {
			t.Fatalf("create request for %s: %v", path, err)
		}
		req.Header.Set(httpkit.HeaderContentType, "application/grpc")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST %s without MountReflection status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestServiceRegistrarMountReflectionServesV1AndV1Alpha(t *testing.T) {
	t.Parallel()

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)

	for _, svcName := range []string{"ZebraService", "AlphaService"} {
		sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
			Package: "reflectdemo.v1",
			Name:    svcName,
			Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			Methods: []rpckittest.MethodSpec{{
				Name: "Ping",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			}},
		})
		proc := "/" + string(sd.FullName()) + "/Ping"
		reg.MountRouter(router, sd, func(srv *connect.Server) {
			registerUnaryString(srv, proc, func(_ context.Context, _ *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
				return wrapperspb.String("ok"), nil
			})
		})
	}

	reg.MountReflection(router)

	srv := httptest.NewTestServer(t, router)
	srv.EnableHTTP2 = true

	client := grpcreflect.NewClient(rpckit.NewClient(srv.Client(), "https://example.com", connecthttp.WithGRPC()))
	streamCtx, info := connect.NewClientContext(t.Context())
	stream := client.NewStream(streamCtx)
	names, err := stream.ListServices()
	if err != nil {
		t.Fatalf("reflection v1 ListServices() failed: %v", err)
	}
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatalf("reflection v1 stream.Close() failed: %v", closeErr)
	}

	if gotProc := info.Spec.Procedure; gotProc != "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo" {
		t.Fatalf("reflection stream procedure = %q, want v1 endpoint", gotProc)
	}

	wantNames := []protoreflect.FullName{
		"reflectdemo.v1.AlphaService",
		"reflectdemo.v1.ZebraService",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("reflection v1 ListServices() = %v, want %v", names, wantNames)
	}

	// Also verify v1alpha endpoint responds with the same registered services over gRPC framing.
	// Protobuf ServerReflectionRequest{list_services: ""} is field 7 (wire type 2, len 0) => [0x3a, 0x00].
	grpcListServicesFrame := []byte{0x00, 0x00, 0x00, 0x00, 0x02, 0x3a, 0x00}
	v1AlphaReq, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"https://example.com/"+grpcreflect.ReflectV1AlphaServiceName+"/ServerReflectionInfo",
		bytes.NewReader(grpcListServicesFrame),
	)
	if err != nil {
		t.Fatalf("create v1alpha request: %v", err)
	}
	v1AlphaReq.Header.Set(httpkit.HeaderContentType, "application/grpc")
	v1AlphaResp, err := srv.Client().Do(v1AlphaReq)
	if err != nil {
		t.Fatalf("POST v1alpha reflection failed: %v", err)
	}
	v1AlphaBody, readErr := io.ReadAll(v1AlphaResp.Body)
	_ = v1AlphaResp.Body.Close()
	if readErr != nil {
		t.Fatalf("read v1alpha reflection body: %v", readErr)
	}
	if v1AlphaResp.StatusCode != http.StatusOK {
		t.Fatalf("v1alpha reflection status = %d, want 200", v1AlphaResp.StatusCode)
	}
	for _, wantSvc := range []string{"reflectdemo.v1.AlphaService", "reflectdemo.v1.ZebraService"} {
		if !strings.Contains(string(v1AlphaBody), wantSvc) {
			t.Fatalf("v1alpha reflection response missing service %q", wantSvc)
		}
	}
}

func TestMountReflectionStandaloneNormalizationAndNilSafety(t *testing.T) {
	t.Parallel()

	// Nil safety.
	rpckit.MountReflection(nil, "demo.v1.Ignored")
	var nilReg *rpckit.ServiceRegistrar
	nilReg.MountReflection(httpkit.NewRouter())

	router := httpkit.NewRouter()
	rpckit.MountReflection(router, "/demo.v1.ZetaService/", "  demo.v1.AlphaService ", "demo.v1.AlphaService", "", "/")

	srv := httptest.NewTestServer(t, router)
	srv.EnableHTTP2 = true

	client := grpcreflect.NewClient(rpckit.NewClient(srv.Client(), "https://example.com", connecthttp.WithGRPC()))
	stream := client.NewStream(t.Context())
	names, err := stream.ListServices()
	if err != nil {
		t.Fatalf("standalone MountReflection ListServices() failed: %v", err)
	}
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatalf("standalone MountReflection stream.Close() failed: %v", closeErr)
	}

	want := []protoreflect.FullName{"demo.v1.AlphaService", "demo.v1.ZetaService"}
	if !slices.Equal(names, want) {
		t.Fatalf("standalone MountReflection ListServices() = %v, want %v", names, want)
	}
}
