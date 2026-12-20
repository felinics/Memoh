package rpckittest

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
)

const (
	defaultPackageName = "demo.v1"
	defaultServiceName = "EchoService"
	defaultFileSuffix  = "service.proto"
	protoSyntax3       = "proto3"
	stringValueType    = ".google.protobuf.StringValue"
)

// MethodSpec describes a synthetic Protobuf RPC method for test descriptor construction.
type MethodSpec struct {
	// Name is the unqualified RPC method name (for example, "Echo").
	Name string
	// Auth attaches the memoh.common.v1.method_auth option when non-nil; leave nil to omit it.
	Auth *commonv1.MethodAuthRule
	// Captcha attaches the memoh.common.v1.captcha option when non-nil; leave nil to omit it.
	Captcha *commonv1.CaptchaRule
	// ClientStreaming marks the method as client-streaming when true.
	ClientStreaming bool
	// ServerStreaming marks the method as server-streaming when true.
	ServerStreaming bool
}

// ServiceSpec describes a synthetic Protobuf service for test descriptor construction.
type ServiceSpec struct {
	// Package sets the enclosing file's Protobuf package name in BuildServiceDescriptor.
	// Defaults to "demo.v1" when empty.
	Package string
	// Name is the unqualified Protobuf service name; defaults to "EchoService" when empty.
	Name string
	// Auth attaches the memoh.common.v1.service_auth option when non-nil; leave nil to omit it.
	Auth *commonv1.ServiceAuthRule
	// Methods declares the RPC methods belonging to the service in order.
	Methods []MethodSpec
}

// BuildServiceDescriptor builds an in-memory protoreflect.ServiceDescriptor from spec,
// defaulting Package to "demo.v1" and Name to "EchoService" when omitted.
func BuildServiceDescriptor(tb testing.TB, spec ServiceSpec) protoreflect.ServiceDescriptor {
	tb.Helper()

	pkgName := strings.TrimSpace(spec.Package)
	if pkgName == "" {
		pkgName = defaultPackageName
	}
	svcName := strings.TrimSpace(spec.Name)
	if svcName == "" {
		svcName = defaultServiceName
	}
	spec.Name = svcName

	fd := BuildFileDescriptor(tb, pkgName, spec)
	sd := fd.Services().ByName(protoreflect.Name(svcName))
	if sd == nil {
		tb.Fatalf("rpckittest: service %q missing from synthetic file descriptor", svcName)
	}
	return sd
}

// BuildFileDescriptor builds an in-memory protoreflect.FileDescriptor declaring pkgName
// (omitted when empty) and the provided services with memoh.common.v1 auth extensions attached.
func BuildFileDescriptor(tb testing.TB, pkgName string, services ...ServiceSpec) protoreflect.FileDescriptor {
	tb.Helper()

	trimmedPkg := strings.TrimSpace(pkgName)
	serviceProtos := make([]*descriptorpb.ServiceDescriptorProto, 0, len(services))
	for i, spec := range services {
		serviceProtos = append(serviceProtos, buildServiceProto(tb, i, spec))
	}

	fdp := &descriptorpb.FileDescriptorProto{
		Syntax:  new(protoSyntax3),
		Name:    new(syntheticProtoPath(trimmedPkg, services)),
		Service: serviceProtos,
	}
	if trimmedPkg != "" {
		fdp.Package = new(trimmedPkg)
	}

	var files protoregistry.Files
	if len(services) > 0 {
		wrappersFile := wrapperspb.File_google_protobuf_wrappers_proto
		optionsFile := commonv1.E_MethodAuth.TypeDescriptor().ParentFile()
		fdp.Dependency = []string{
			wrappersFile.Path(),
			optionsFile.Path(),
		}
		if err := files.RegisterFile(wrappersFile); err != nil {
			tb.Fatalf("rpckittest: register wrapperspb file: %v", err)
		}
		if err := files.RegisterFile(optionsFile); err != nil {
			tb.Fatalf("rpckittest: register options file: %v", err)
		}
	}

	fd, err := protodesc.NewFile(fdp, &files)
	if err != nil {
		tb.Fatalf("rpckittest: build synthetic file descriptor: %v", err)
	}
	return fd
}

func buildServiceProto(tb testing.TB, idx int, spec ServiceSpec) *descriptorpb.ServiceDescriptorProto {
	tb.Helper()

	svcName := resolveServiceName(idx, spec.Name)
	var svcOpts *descriptorpb.ServiceOptions
	if spec.Auth != nil {
		svcOpts = &descriptorpb.ServiceOptions{}
		proto.SetExtension(svcOpts, commonv1.E_ServiceAuth, spec.Auth)
	}

	methods := make([]*descriptorpb.MethodDescriptorProto, 0, len(spec.Methods))
	for _, m := range spec.Methods {
		methods = append(methods, buildMethodProto(tb, svcName, m))
	}

	return &descriptorpb.ServiceDescriptorProto{
		Name:    new(svcName),
		Method:  methods,
		Options: svcOpts,
	}
}

func buildMethodProto(tb testing.TB, svcName string, spec MethodSpec) *descriptorpb.MethodDescriptorProto {
	tb.Helper()

	methodName := strings.TrimSpace(spec.Name)
	if methodName == "" {
		tb.Fatalf("rpckittest: method name must not be empty in service %q", svcName)
	}

	var methodOpts *descriptorpb.MethodOptions
	if spec.Auth != nil || spec.Captcha != nil {
		methodOpts = &descriptorpb.MethodOptions{}
		if spec.Auth != nil {
			proto.SetExtension(methodOpts, commonv1.E_MethodAuth, spec.Auth)
		}
		if spec.Captcha != nil {
			proto.SetExtension(methodOpts, commonv1.E_Captcha, spec.Captcha)
		}
	}

	mp := &descriptorpb.MethodDescriptorProto{
		Name:       new(methodName),
		InputType:  new(stringValueType),
		OutputType: new(stringValueType),
		Options:    methodOpts,
	}
	if spec.ClientStreaming {
		mp.ClientStreaming = new(true)
	}
	if spec.ServerStreaming {
		mp.ServerStreaming = new(true)
	}
	return mp
}

func resolveServiceName(idx int, raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	if idx == 0 {
		return defaultServiceName
	}
	return fmt.Sprintf("%s%d", defaultServiceName, idx+1)
}

func syntheticProtoPath(pkgName string, services []ServiceSpec) string {
	base := defaultFileSuffix
	if len(services) == 1 {
		base = strings.ToLower(resolveServiceName(0, services[0].Name)) + ".proto"
	}
	if pkgName == "" {
		return base
	}
	return strings.ReplaceAll(pkgName, ".", "/") + "/" + base
}
