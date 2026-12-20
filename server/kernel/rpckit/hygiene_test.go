package rpckit_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func buildHygieneTestDescriptor(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()

	mapEntryField := func(name string, number int32, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		fd := &descriptorpb.FieldDescriptorProto{
			Name:     new(name),
			Number:   new(number),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:     typ.Enum(),
			JsonName: new(name),
		}
		if typeName != "" {
			fd.TypeName = new(typeName)
		}
		return fd
	}

	nestedMsg := &descriptorpb.DescriptorProto{
		Name: new("Nested"),
		Field: []*descriptorpb.FieldDescriptorProto{
			{
				Name:     new("leaf"),
				Number:   new(int32(1)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				JsonName: new("leaf"),
			},
			{
				Name:     new("child"),
				Number:   new(int32(2)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: new(".hygiene.v1.Nested"),
				JsonName: new("child"),
			},
		},
	}

	strMapEntry := &descriptorpb.DescriptorProto{
		Name:    new("LabelsEntry"),
		Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
		Field: []*descriptorpb.FieldDescriptorProto{
			mapEntryField("key", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
			mapEntryField("value", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
		},
	}
	msgMapEntry := &descriptorpb.DescriptorProto{
		Name:    new("ItemsEntry"),
		Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
		Field: []*descriptorpb.FieldDescriptorProto{
			mapEntryField("key", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
			mapEntryField("value", 2, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".hygiene.v1.Nested"),
		},
	}

	payloadMsg := &descriptorpb.DescriptorProto{
		Name:       new("Payload"),
		NestedType: []*descriptorpb.DescriptorProto{strMapEntry, msgMapEntry},
		Field: []*descriptorpb.FieldDescriptorProto{
			{
				Name:     new("title"),
				Number:   new(int32(1)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				JsonName: new("title"),
			},
			{
				Name:     new("raw_blob"),
				Number:   new(int32(2)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum(),
				JsonName: new("rawBlob"),
			},
			{
				Name:     new("tags"),
				Number:   new(int32(3)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				JsonName: new("tags"),
			},
			{
				Name:     new("nested"),
				Number:   new(int32(4)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: new(".hygiene.v1.Nested"),
				JsonName: new("nested"),
			},
			{
				Name:     new("labels"),
				Number:   new(int32(5)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: new(".hygiene.v1.Payload.LabelsEntry"),
				JsonName: new("labels"),
			},
			{
				Name:     new("items"),
				Number:   new(int32(6)),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: new(".hygiene.v1.Payload.ItemsEntry"),
				JsonName: new("items"),
			},
		},
	}

	fdp := &descriptorpb.FileDescriptorProto{
		Syntax:      new("proto3"),
		Name:        new("hygiene/v1/payload.proto"),
		Package:     new("hygiene.v1"),
		MessageType: []*descriptorpb.DescriptorProto{nestedMsg, payloadMsg},
	}
	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		t.Fatalf("protodesc.NewFile: %v", err)
	}
	return fd.Messages().ByName("Payload")
}

func assertInvalidStringError(t *testing.T, err error, wantField string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected invalid string error for field %q, got nil", wantField)
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		t.Fatalf("expected *apperr.Error, got %T (%v)", err, err)
	}
	if ae.Kind != apperr.KindInvalidInput || ae.Code != rpckit.CodeInvalidString {
		t.Fatalf("got (%s, %q), want (invalid_input, %q)", ae.Kind, ae.Code, rpckit.CodeInvalidString)
	}
	if len(ae.Violations) != 1 || ae.Violations[0].Field != wantField {
		t.Fatalf("violations = %+v, want field %q", ae.Violations, wantField)
	}
}

func TestValidateProtoMessageNestedListsMapsUnicodeAndDepthGuard(t *testing.T) {
	t.Parallel()

	md := buildHygieneTestDescriptor(t)
	nestedMD := md.ParentFile().Messages().ByName("Nested")
	titleFD := md.Fields().ByName("title")
	rawBlobFD := md.Fields().ByName("raw_blob")
	tagsFD := md.Fields().ByName("tags")
	nestedFD := md.Fields().ByName("nested")
	labelsFD := md.Fields().ByName("labels")
	itemsFD := md.Fields().ByName("items")
	leafFD := nestedMD.Fields().ByName("leaf")
	childFD := nestedMD.Fields().ByName("child")

	// Nil and typed-nil messages pass safely.
	if err := rpckit.ValidateProtoMessage(nil); err != nil {
		t.Fatalf("ValidateProtoMessage(nil) = %v", err)
	}
	var typedNil *wrapperspb.StringValue
	if err := rpckit.ValidateProtoMessage(typedNil); err != nil {
		t.Fatalf("ValidateProtoMessage(typedNil) = %v", err)
	}

	// Valid Unicode, emoji, CJK, and arbitrary binary bytes (containing NUL & non-UTF-8) pass.
	valid := dynamicpb.NewMessage(md)
	valid.Set(titleFD, protoreflect.ValueOfString("你好世界 🚀 café — résumé"))
	valid.Set(rawBlobFD, protoreflect.ValueOfBytes([]byte{0x00, 0xff, 0xfe, 0x00, 'a'}))
	validTags := valid.Mutable(tagsFD).List()
	validTags.Append(protoreflect.ValueOfString("日本語"))
	validTags.Append(protoreflect.ValueOfString("Ελληνικά"))
	validNested := dynamicpb.NewMessage(nestedMD)
	validNested.Set(leafFD, protoreflect.ValueOfString("clean leaf"))
	valid.Set(nestedFD, protoreflect.ValueOfMessage(validNested))
	valid.Mutable(labelsFD).Map().Set(protoreflect.ValueOfString("env").MapKey(), protoreflect.ValueOfString("生产环境"))
	if err := rpckit.ValidateProtoMessage(valid); err != nil {
		t.Fatalf("expected valid Unicode & binary bytes to pass, got %v", err)
	}

	// Scalar string with NUL byte.
	badTitle := dynamicpb.NewMessage(md)
	badTitle.Set(titleFD, protoreflect.ValueOfString("hello\x00world"))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badTitle), "title")

	// Scalar string with invalid UTF-8.
	badUTF8 := dynamicpb.NewMessage(md)
	badUTF8.Set(titleFD, protoreflect.ValueOfString(string([]byte{'o', 'k', 0xff, 0xfe})))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badUTF8), "title")

	// Repeated string with NUL byte at index 1.
	badRepeated := dynamicpb.NewMessage(md)
	badList := badRepeated.Mutable(tagsFD).List()
	badList.Append(protoreflect.ValueOfString("clean"))
	badList.Append(protoreflect.ValueOfString("bad\x00tag"))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badRepeated), "tags[1]")

	// Nested message field with NUL byte.
	badNested := dynamicpb.NewMessage(md)
	inner := dynamicpb.NewMessage(nestedMD)
	inner.Set(leafFD, protoreflect.ValueOfString("deep\x00leaf"))
	badNested.Set(nestedFD, protoreflect.ValueOfMessage(inner))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badNested), "nested.leaf")

	// Map key with NUL byte.
	badMapKey := dynamicpb.NewMessage(md)
	badMapKey.Mutable(labelsFD).Map().Set(protoreflect.ValueOfString("bad\x00key").MapKey(), protoreflect.ValueOfString("ok"))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badMapKey), "labels.key")

	// Map string value with invalid UTF-8.
	badMapVal := dynamicpb.NewMessage(md)
	badMapVal.Mutable(labelsFD).Map().Set(protoreflect.ValueOfString("env").MapKey(), protoreflect.ValueOfString(string([]byte{0xc3, 0x28})))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badMapVal), "labels.env")

	// Map message value with nested NUL byte.
	badMapMsg := dynamicpb.NewMessage(md)
	itemVal := dynamicpb.NewMessage(nestedMD)
	itemVal.Set(leafFD, protoreflect.ValueOfString("item\x00bad"))
	badMapMsg.Mutable(itemsFD).Map().Set(protoreflect.ValueOfString("k1").MapKey(), protoreflect.ValueOfMessage(itemVal))
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badMapMsg), "items.k1.leaf")

	// Standard generated proto message with repeated nested messages & map (commonv1.ErrorDetail).
	badDetail := &commonv1.ErrorDetail{
		Code: "ok",
		FieldViolations: []*commonv1.FieldViolation{
			{Field: "email", Code: "bad", Description: "contains\x00nul"},
		},
	}
	assertInvalidStringError(t, rpckit.ValidateProtoMessage(badDetail), "field_violations[0].description")

	// Pathological deep nesting (> 64 levels) fails closed with KindInvalidInput rather than overflowing stack.
	deep := dynamicpb.NewMessage(md)
	cur := dynamicpb.NewMessage(nestedMD)
	deep.Set(nestedFD, protoreflect.ValueOfMessage(cur))
	for range 70 {
		next := dynamicpb.NewMessage(nestedMD)
		cur.Set(childFD, protoreflect.ValueOfMessage(next))
		cur = next
	}
	err := rpckit.ValidateProtoMessage(deep)
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != rpckit.CodeInvalidString {
		t.Fatalf("expected depth guard KindInvalidInput/%s, got %v", rpckit.CodeInvalidString, err)
	}
}

func TestAuthInterceptorInputHygieneUnaryStreamingAndAuthOrdering(t *testing.T) {
	t.Parallel()

	sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
		Package: "testrpc.v1",
		Name:    "HygieneService",
		Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name: "PublicEcho",
				Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
			},
			{
				Name: "PrivateEcho",
				Auth: &commonv1.MethodAuthRule{
					Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
					Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
					AllowMachine: true,
					Permission:   "resource:read",
				},
			},
			{
				Name:            "PrivateStream",
				Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Scope: commonv1.AuthScope_AUTH_SCOPE_TENANT, AllowMachine: true, Permission: "resource:read"},
				ServerStreaming: true,
			},
		},
	})

	const prefix = "/testrpc.v1.HygieneService/"
	var handlerCalls int

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	rt := httpkit.NewRouter()
	reg.MountRouter(rt, sd, func(srv *connect.Server) {
		unary := func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			handlerCalls++
			return wrapperspb.String("ok:" + req.GetValue()), nil
		}
		stream := func(_ context.Context, req *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
			handlerCalls++
			return send(wrapperspb.String("stream:" + req.GetValue()))
		}
		registerUnaryString(srv, prefix+"PublicEcho", unary)
		registerUnaryString(srv, prefix+"PrivateEcho", unary)
		registerServerStreamString(srv, prefix+"PrivateStream", stream)
	})

	authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == "tok_ok" {
			return authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        uuid.NewV7(),
				TenantID:       uuid.NewV7(),
				Permissions:    []authctx.Permission{"resource:read"},
			}, nil
		}
		return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
	})

	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil))
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL, connecthttp.WithProtoJSON())
	callUnary := func(proc, bearer, val string) (string, error) {
		ctx, info := connect.NewClientContext(t.Context())
		if bearer != "" {
			info.RequestHeader().Set("Authorization", "Bearer "+bearer)
		}
		resp, err := callUnaryString(ctx, cli, proc, val)
		if err != nil {
			return "", err
		}
		return resp.GetValue(), nil
	}

	callStream := func(proc, bearer, val string) ([]string, error) {
		ctx, info := connect.NewClientContext(t.Context())
		if bearer != "" {
			info.RequestHeader().Set("Authorization", "Bearer "+bearer)
		}
		return callServerStreamString(ctx, cli, proc, val)
	}

	// 1. Unauthenticated caller sending NUL byte to private unary & streaming RPCs still gets 401 Unauthenticated.
	if _, err := callUnary(prefix+"PrivateEcho", "", "evil\x00nul"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauth PrivateEcho with NUL code = %v, want unauthenticated", connect.CodeOf(err))
	}
	if _, err := callStream(prefix+"PrivateStream", "", "evil\x00nul"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauth PrivateStream with NUL code = %v, want unauthenticated", connect.CodeOf(err))
	}

	// 2. Public endpoint rejects NUL byte with CodeInvalidArgument + FieldViolation before handler executes.
	_, pubErr := callUnary(prefix+"PublicEcho", "", "bad\x00payload")
	if connect.CodeOf(pubErr) != connect.CodeInvalidArgument {
		t.Fatalf("PublicEcho with NUL code = %v, want invalid_argument", connect.CodeOf(pubErr))
	}
	if ed, ok := rpckit.ExtractErrorDetail(pubErr); !ok || ed.GetCode() != rpckit.CodeInvalidString ||
		len(ed.GetFieldViolations()) != 1 || ed.GetFieldViolations()[0].GetField() != "value" {
		t.Fatalf("unexpected PublicEcho NUL ErrorDetail: %+v (ok=%v)", ed, ok)
	}

	// 3. Authenticated unary & streaming RPCs reject NUL byte with CodeInvalidArgument + FieldViolation before handler executes.
	_, privErr := callUnary(prefix+"PrivateEcho", "tok_ok", "bad\x00payload")
	if connect.CodeOf(privErr) != connect.CodeInvalidArgument {
		t.Fatalf("PrivateEcho with NUL code = %v, want invalid_argument", connect.CodeOf(privErr))
	}
	if ed, ok := rpckit.ExtractErrorDetail(privErr); !ok || ed.GetCode() != rpckit.CodeInvalidString ||
		len(ed.GetFieldViolations()) != 1 || ed.GetFieldViolations()[0].GetField() != "value" {
		t.Fatalf("unexpected PrivateEcho NUL ErrorDetail: %+v (ok=%v)", ed, ok)
	}

	_, streamErr := callStream(prefix+"PrivateStream", "tok_ok", "stream\x00nul")
	if connect.CodeOf(streamErr) != connect.CodeInvalidArgument {
		t.Fatalf("PrivateStream with NUL code = %v, want invalid_argument", connect.CodeOf(streamErr))
	}
	if ed, ok := rpckit.ExtractErrorDetail(streamErr); !ok || ed.GetCode() != rpckit.CodeInvalidString ||
		len(ed.GetFieldViolations()) != 1 || ed.GetFieldViolations()[0].GetField() != "value" {
		t.Fatalf("unexpected PrivateStream NUL ErrorDetail: %+v (ok=%v)", ed, ok)
	}

	if handlerCalls != 0 {
		t.Fatalf("rejected NUL-byte requests invoked handler %d times, want 0", handlerCalls)
	}

	// 4. Valid Unicode payloads pass through cleanly on both Unary and Streaming.
	if got, err := callUnary(prefix+"PrivateEcho", "tok_ok", "héllo 世界 🚀"); err != nil || got != "ok:héllo 世界 🚀" {
		t.Fatalf("PrivateEcho valid Unicode = (%q, %v)", got, err)
	}
	if got, err := callStream(prefix+"PrivateStream", "tok_ok", "héllo 世界 🚀"); err != nil || len(got) != 1 || got[0] != "stream:héllo 世界 🚀" {
		t.Fatalf("PrivateStream valid Unicode = (%v, %v)", got, err)
	}
}
