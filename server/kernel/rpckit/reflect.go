package rpckit

import (
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/grpcreflect/v2"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const reflectionMethodName = "ServerReflectionInfo"

// MountReflection explicitly mounts gRPC Server Reflection v1 and v1alpha handlers onto router
// exposing the deduplicated, sorted set of fully-qualified Protobuf service names.
func MountReflection(router *httpkit.Router, services ...string) {
	if router == nil {
		return
	}
	names := normalizeServiceNames(services)
	srv := connect.NewServer()
	grpcreflect.Register(srv, grpcreflect.WithNamer(grpcreflect.NamerFunc(func() []string {
		return slices.Clone(names)
	})))

	subMux := http.NewServeMux()
	connecthttp.Mount(subMux, srv)

	pathV1 := "/" + grpcreflect.ReflectV1ServiceName + "/"
	router.MountConnectProcedures(pathV1, []string{pathV1 + reflectionMethodName}, subMux)

	pathV1Alpha := "/" + grpcreflect.ReflectV1AlphaServiceName + "/"
	router.MountConnectProcedures(pathV1Alpha, []string{pathV1Alpha + reflectionMethodName}, subMux)
}

// MountReflection explicitly mounts gRPC Server Reflection v1 and v1alpha handlers onto router
// for all ConnectRPC services registered on r.
func (r *ServiceRegistrar) MountReflection(router *httpkit.Router) {
	if r == nil || router == nil {
		return
	}
	MountReflection(router, r.RegisteredServices()...)
}

func normalizeServiceName(raw string) string {
	return strings.Trim(strings.TrimSpace(raw), "/")
}

func normalizeServiceNames(services []string) []string {
	if len(services) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(services))
	out := make([]string, 0, len(services))
	for _, raw := range services {
		name := normalizeServiceName(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
