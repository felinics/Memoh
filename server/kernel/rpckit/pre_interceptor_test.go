package rpckit

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	_ "google.golang.org/protobuf/types/known/durationpb"
	_ "google.golang.org/protobuf/types/known/timestamppb"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestConnectProjectionRespectsAncestry(t *testing.T) {
	t.Parallel()
	inner := connect.NewError(connect.CodeInvalidArgument, "inner")
	other := connect.NewError(connect.CodeNotFound, "other")
	opaque := apperr.Wrap(inner, apperr.KindInternal, "outer", "outer")
	for _, tail := range []error{nil, inner, other, errors.Join(inner, other)} {
		if got, found := firstConnectError(errors.Join(opaque, tail)); got != nil || !found {
			t.Fatal("adding siblings exposed a masked cause")
		}
		if got, _ := firstConnectError(errors.Join(other, opaque, tail)); got != other {
			t.Fatal("adding siblings changed the first unmasked error")
		}
	}
}

func TestToConnectErrorWrappedPublicContractAndInternalSanitization(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	innerBadInput := connect.NewError(connect.CodeInvalidArgument, "secret-inner-bad-input")
	innerPublic := connect.NewError(connect.CodeInvalidArgument, "public invalid input")
	outerForbidden := apperr.Wrap(innerBadInput, apperr.KindPermissionDenied, "tenant.forbidden", "access denied")
	outerInternal := apperr.Wrap(innerBadInput, apperr.KindInternal, "db.query_failed", "service failure")
	independentAppErr := apperr.New(apperr.KindPermissionDenied, "iam.denied", "denied")
	remoteErr := connect.NewError(connect.CodePermissionDenied, "upstream-remote-secret").WithRemote()
	rawInternalConnect := connect.NewError(connect.CodeInternal, "raw-connect-internal-secret")
	rawGoErr := errors.New("raw-db-password-secret")
	unknownReceive := classifyReceiveTransportError(
		ctx,
		connect.Spec{StreamType: connect.StreamTypeBidi},
		connect.NewError(connect.CodeUnknown, "raw-transport-crash").WithCause(rawGoErr),
	)

	cases := []struct {
		name           string
		err            error
		wantCode       connect.Code
		wantDetailCode string
		wantMessage    string
		forbidSubstrs  []string
	}{
		{
			name:           "wrapped_apperr_projects_outer_public_contract",
			err:            fmt.Errorf("service wrap: %w", outerForbidden),
			wantCode:       connect.CodePermissionDenied,
			wantDetailCode: "tenant.forbidden",
			wantMessage:    "access denied",
			forbidSubstrs:  []string{"secret-inner-bad-input", "service wrap"},
		},
		{
			name:           "joined_apperr_masks_wrapped_connect_cause",
			err:            errors.Join(outerForbidden, innerBadInput),
			wantCode:       connect.CodePermissionDenied,
			wantDetailCode: "tenant.forbidden",
			wantMessage:    "access denied",
			forbidSubstrs:  []string{"secret-inner-bad-input"},
		},
		{
			name:           "joined_internal_apperr_hides_wrapped_connect_cause",
			err:            errors.Join(outerInternal, innerBadInput),
			wantCode:       connect.CodeInternal,
			wantDetailCode: "db.query_failed",
			wantMessage:    "service failure",
			forbidSubstrs:  []string{"secret-inner-bad-input"},
		},
		{
			name:           "joined_independent_apperr_and_connect_projects_sibling_connect",
			err:            errors.Join(independentAppErr, innerPublic),
			wantCode:       connect.CodeInvalidArgument,
			wantDetailCode: codeInvalidArgument,
			wantMessage:    "public invalid input",
			forbidSubstrs:  []string{"iam.denied"},
		},
		{
			name:           "connect_error_wrapping_apperr_projects_outer_connect",
			err:            innerPublic.WithCause(independentAppErr),
			wantCode:       connect.CodeInvalidArgument,
			wantDetailCode: codeInvalidArgument,
			wantMessage:    "public invalid input",
			forbidSubstrs:  []string{"iam.denied"},
		},
		{
			name:           "wrapped_remote_connect_error_sanitizes_to_internal",
			err:            fmt.Errorf("upstream call: %w", remoteErr),
			wantCode:       connect.CodeInternal,
			wantDetailCode: apperr.CodeInternalError,
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"upstream-remote-secret", "upstream call"},
		},
		{
			name:           "joined_remote_connect_error_sanitizes_to_internal",
			err:            errors.Join(remoteErr, innerPublic),
			wantCode:       connect.CodeInternal,
			wantDetailCode: apperr.CodeInternalError,
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"upstream-remote-secret", "public invalid input"},
		},
		{
			name:           "wrapped_internal_connect_error_sanitizes_message",
			err:            fmt.Errorf("handler wrap: %w", rawInternalConnect),
			wantCode:       connect.CodeInternal,
			wantDetailCode: "rpc.internal",
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"raw-connect-internal-secret", "handler wrap"},
		},
		{
			name:           "wrapped_plain_go_error_sanitizes_to_internal",
			err:            fmt.Errorf("repo query: %w", rawGoErr),
			wantCode:       connect.CodeInternal,
			wantDetailCode: apperr.CodeInternalError,
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"raw-db-password-secret", "repo query"},
		},
		{
			name:           "typed_nil_connect_error_in_join_sanitizes_without_exposing_sibling",
			err:            errors.Join((*connect.Error)(nil), innerPublic),
			wantCode:       connect.CodeInternal,
			wantDetailCode: apperr.CodeInternalError,
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"public invalid input"},
		},
		{
			name:           "receive_unknown_transport_error_sanitizes_cause",
			err:            unknownReceive,
			wantCode:       connect.CodeInternal,
			wantDetailCode: apperr.CodeInternalError,
			wantMessage:    sanitizedInternalMsg,
			forbidSubstrs:  []string{"raw-transport-crash", "raw-db-password-secret"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := ToConnectError(ctx, tc.err)
			ce, ok := errors.AsType[*connect.Error](got)
			if !ok {
				t.Fatalf("ToConnectError returned %T, want *connect.Error", got)
			}
			if ce.Code() != tc.wantCode {
				t.Fatalf("code = %v, want %v", ce.Code(), tc.wantCode)
			}
			if ce.Message() != tc.wantMessage {
				t.Fatalf("message = %q, want %q", ce.Message(), tc.wantMessage)
			}
			ed, hasDetail := ExtractErrorDetail(got)
			if !hasDetail {
				t.Fatal("expected structured ErrorDetail on projected connect error")
			}
			if ed.GetCode() != tc.wantDetailCode {
				t.Fatalf("detail.Code = %q, want %q", ed.GetCode(), tc.wantDetailCode)
			}
			detailJSON := protojson.Format(ed)
			for _, forbidden := range tc.forbidSubstrs {
				if strings.Contains(ce.Message(), forbidden) || strings.Contains(detailJSON, forbidden) {
					t.Fatalf("internal text %q leaked into public error: msg=%q detail=%s", forbidden, ce.Message(), detailJSON)
				}
			}
		})
	}
}

func TestClassifyPreInterceptorRejectionExtractsSanitizedFieldViolations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		status         int
		body           string
		wantStatus     int
		wantCode       string
		wantField      string
		wantVCode      string
		wantParamKey   string
		wantParamVal   string
		forbidInOutput string
	}{
		{
			name:           "protojson_invalid_int64_strips_raw_user_value",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: (line 1:20): invalid value for int64 field unitAmountMinor: \"secret_raw_123\""}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "unit_amount_minor",
			wantVCode:      apperr.ViolationInvalidType,
			wantParamKey:   "expected_type",
			wantParamVal:   "int64",
			forbidInOutput: "secret_raw_123",
		},
		{
			name:           "protojson_invalid_enum_strips_raw_user_value",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: invalid value for enum field severityLevel: \"SECRET_ENUM_VALUE\""}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "severity_level",
			wantVCode:      apperr.ViolationInvalidEnum,
			wantParamKey:   "expected_type",
			wantParamVal:   "enum",
			forbidInOutput: "SECRET_ENUM_VALUE",
		},
		{
			name:       "protojson_duplicate_field",
			status:     http.StatusBadRequest,
			body:       `{"code":"invalid_argument","message":"unmarshal message: proto: (line 1:12): duplicate field \"displayName\""}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   codeInvalidArgument,
			wantField:  "display_name",
			wantVCode:  apperr.ViolationDuplicate,
		},
		{
			name:       "protojson_unknown_field",
			status:     http.StatusBadRequest,
			body:       `{"code":"invalid_argument","message":"unmarshal message: proto: (line 1:2): unknown field \"extraToken\""}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   codeInvalidArgument,
			wantField:  "extra_token",
			wantVCode:  apperr.ViolationUnknownField,
		},
		{
			name:           "protojson_oversized_unknown_field_falls_back_to_body",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: (line 1:2): unknown field \"` + strings.Repeat("x", 128) + `\""}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "body",
			wantVCode:      apperr.ViolationUnknownField,
			forbidInOutput: strings.Repeat("x", 65),
		},
		{
			name:       "protojson_oneof_conflict",
			status:     http.StatusBadRequest,
			body:       `{"code":"invalid_argument","message":"unmarshal message: proto: error parsing \"emailAddress\", oneof memoh.iam.v1.Req.target is already set"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   codeInvalidArgument,
			wantField:  "email_address",
			wantVCode:  apperr.ViolationConflict,
		},
		{
			name:           "protojson_invalid_timestamp",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: invalid google.protobuf.Timestamp value \"sensitive-date-raw\""}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "body",
			wantVCode:      apperr.ViolationInvalidFormat,
			forbidInOutput: "sensitive-date-raw",
		},
		{
			name:           "protojson_duration_out_of_range",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: google.protobuf.Duration value out of range: \"99999999999999s\""}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "body",
			wantVCode:      apperr.ViolationOutOfRange,
			forbidInOutput: "99999999999999s",
		},
		{
			name:           "protojson_syntax_error",
			status:         http.StatusBadRequest,
			body:           `{"code":"invalid_argument","message":"unmarshal message: proto: syntax error (line 1:2): unexpected token secret_tok"}`,
			wantStatus:     http.StatusBadRequest,
			wantCode:       codeInvalidArgument,
			wantField:      "body",
			wantVCode:      apperr.ViolationInvalidSyntax,
			forbidInOutput: "secret_tok",
		},
		{
			name:       "method_not_allowed",
			status:     http.StatusMethodNotAllowed,
			body:       ``,
			wantStatus: http.StatusMethodNotAllowed,
			wantCode:   httpkit.CodeMethodNotAllowed,
			wantField:  "http.method",
			wantVCode:  apperr.ViolationNotAllowed,
		},
		{
			name:       "unsupported_media_type",
			status:     http.StatusUnsupportedMediaType,
			body:       ``,
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   codeUnsupportedMediaType,
			wantField:  "http.content_type",
			wantVCode:  apperr.ViolationNotAllowed,
		},
		{
			name:       "http_version_not_supported",
			status:     http.StatusHTTPVersionNotSupported,
			body:       ``,
			wantStatus: http.StatusHTTPVersionNotSupported,
			wantCode:   codeVersionNotSupported,
			wantField:  "http.version",
			wantVCode:  apperr.ViolationNotAllowed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotStatus, err := classifyPreInterceptorRejection(tc.status, []byte(tc.body))
			if gotStatus != tc.wantStatus {
				t.Fatalf("status = %d, want %d", gotStatus, tc.wantStatus)
			}
			ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, tc.wantCode)
			v := apperrtest.RequireViolation(t, ae, tc.wantField, tc.wantVCode)
			if tc.wantParamKey != "" {
				_ = apperrtest.RequireViolationWithParam(t, ae, tc.wantField, tc.wantVCode, tc.wantParamKey, tc.wantParamVal)
			}
			if tc.forbidInOutput != "" {
				if strings.Contains(ae.Message, tc.forbidInOutput) || strings.Contains(v.Description, tc.forbidInOutput) {
					t.Fatalf("raw user input %q leaked into error output: msg=%q desc=%q", tc.forbidInOutput, ae.Message, v.Description)
				}
			}
		})
	}
}

func TestCamelToSnake(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"unitAmountMinor": "unit_amount_minor",
		"tenantID":        "tenant_id",
		"userURLPath":     "user_url_path",
		"already_snake":   "already_snake",
		"email":           "email",
		"":                "body",
	}
	for in, want := range cases {
		if got := camelToSnake(in); got != want {
			t.Errorf("camelToSnake(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClassifyReceiveTransportErrorSanitizesNonConnectAndStreamingPaths(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	// Non-Connect unary (e.g. application/grpc-web+json or application/grpc+json) and streaming RPCs do not defer
	// to the Connect unary pre-interceptor and must still sanitize protojson decode & max_bytes errors.
	specs := []connect.Spec{
		{StreamType: connect.StreamTypeUnary},
		{StreamType: connect.StreamTypeBidi},
	}

	for _, spec := range specs {
		rawDecode := connect.NewError(
			connect.CodeInvalidArgument,
			`unmarshal message: proto: (line 1:20): invalid value for int64 field unitAmountMinor: "secret_raw_123"`,
		)
		gotDecode := classifyReceiveTransportError(ctx, spec, rawDecode)
		ae := apperrtest.RequireError(t, gotDecode, apperr.KindInvalidInput, codeInvalidArgument)
		v := apperrtest.RequireViolationWithParam(t, ae, "unit_amount_minor", apperr.ViolationInvalidType, "expected_type", "int64")
		if strings.Contains(ae.Message, "secret_raw_123") || strings.Contains(v.Description, "secret_raw_123") {
			t.Fatalf("raw user input leaked on streamType=%v: msg=%q desc=%q", spec.StreamType, ae.Message, v.Description)
		}

		oversizedKey := strings.Repeat("k", 96)
		rawUnknown := connect.NewError(
			connect.CodeInvalidArgument,
			`unmarshal message: proto: unknown field "`+oversizedKey+`"`,
		)
		gotUnknown := classifyReceiveTransportError(ctx, spec, rawUnknown)
		aeUnknown := apperrtest.RequireError(t, gotUnknown, apperr.KindInvalidInput, codeInvalidArgument)
		_ = apperrtest.RequireViolation(t, aeUnknown, defaultBodyField, apperr.ViolationUnknownField)
		if strings.Contains(aeUnknown.Message, oversizedKey) {
			t.Fatalf("oversized unknown key reflected in message: %q", aeUnknown.Message)
		}

		rawTooLarge := connect.NewError(
			connect.CodeResourceExhausted,
			"message size 1048577 exceeds max_bytes 1048576",
		)
		gotTooLarge := classifyReceiveTransportError(ctx, spec, rawTooLarge)
		aeLarge := apperrtest.RequireError(t, gotTooLarge, apperr.KindResourceExhausted, apperr.CodePayloadTooLarge)
		env := apperr.Resolve(aeLarge, "", "")
		if env.HTTPStatus != http.StatusRequestEntityTooLarge {
			t.Fatalf("HTTPStatus = %d, want 413 for streamType=%v", env.HTTPStatus, spec.StreamType)
		}
		if strings.Contains(env.Message, "1048577") || strings.Contains(env.Message, "1048576") {
			t.Fatalf("internal max_bytes leaked: %q", env.Message)
		}
	}
}

func buildProtoJSONProbeDescriptor(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()

	fdp := &descriptorpb.FileDescriptorProto{
		Name:    new("rpckit/protojson_probe.proto"),
		Package: new("testrpc.v1"),
		Syntax:  new("proto3"),
		Dependency: []string{
			"google/protobuf/timestamp.proto",
			"google/protobuf/duration.proto",
		},
		EnumType: []*descriptorpb.EnumDescriptorProto{{
			Name: new("Severity"),
			Value: []*descriptorpb.EnumValueDescriptorProto{
				{Name: new("SEVERITY_UNSPECIFIED"), Number: new(int32(0))},
				{Name: new("SEVERITY_HIGH"), Number: new(int32(1))},
			},
		}},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: new("ProbeRequest"),
			Field: []*descriptorpb.FieldDescriptorProto{
				{
					Name:     new("unit_amount_minor"),
					JsonName: new("unitAmountMinor"),
					Number:   new(int32(1)),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum(),
				},
				{
					Name:     new("severity_level"),
					JsonName: new("severityLevel"),
					Number:   new(int32(2)),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(),
					TypeName: new(".testrpc.v1.Severity"),
				},
				{
					Name:     new("display_name"),
					JsonName: new("displayName"),
					Number:   new(int32(3)),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				},
				{
					Name:       new("email_address"),
					JsonName:   new("emailAddress"),
					Number:     new(int32(4)),
					Label:      descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:       descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
					OneofIndex: new(int32(0)),
				},
				{
					Name:       new("phone_number"),
					JsonName:   new("phoneNumber"),
					Number:     new(int32(5)),
					Label:      descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:       descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
					OneofIndex: new(int32(0)),
				},
				{
					Name:     new("created_at"),
					JsonName: new("createdAt"),
					Number:   new(int32(6)),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
					TypeName: new(".google.protobuf.Timestamp"),
				},
				{
					Name:     new("timeout"),
					JsonName: new("timeout"),
					Number:   new(int32(7)),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
					TypeName: new(".google.protobuf.Duration"),
				},
			},
			OneofDecl: []*descriptorpb.OneofDescriptorProto{{
				Name: new("target"),
			}},
		}},
	}

	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatalf("protodesc.NewFile: %v", err)
	}
	return fd.Messages().ByName("ProbeRequest")
}

func TestProtoJSONRegexesLockedAgainstLiveUnmarshalErrors(t *testing.T) {
	t.Parallel()

	md := buildProtoJSONProbeDescriptor(t)

	cases := []struct {
		name           string
		payload        string
		wantField      string
		wantVCode      string
		wantParamKey   string
		wantParamVal   string
		forbidInOutput string
	}{
		{
			name:           "invalid_int64_field_value",
			payload:        `{"unitAmountMinor":"secret_raw_123"}`,
			wantField:      "unit_amount_minor",
			wantVCode:      apperr.ViolationInvalidType,
			wantParamKey:   "expected_type",
			wantParamVal:   "int64",
			forbidInOutput: "secret_raw_123",
		},
		{
			name:           "invalid_enum_field_value",
			payload:        `{"severityLevel":"SECRET_ENUM_VALUE"}`,
			wantField:      "severity_level",
			wantVCode:      apperr.ViolationInvalidEnum,
			wantParamKey:   "expected_type",
			wantParamVal:   "enum",
			forbidInOutput: "SECRET_ENUM_VALUE",
		},
		{
			name:      "duplicate_field",
			payload:   `{"displayName":"first","displayName":"second"}`,
			wantField: "display_name",
			wantVCode: apperr.ViolationDuplicate,
		},
		{
			name:           "unknown_field",
			payload:        `{"extraToken":"secret_val"}`,
			wantField:      "extra_token",
			wantVCode:      apperr.ViolationUnknownField,
			forbidInOutput: "secret_val",
		},
		{
			name:           "oneof_conflict",
			payload:        `{"emailAddress":"alice@example.com","phoneNumber":"secret_555"}`,
			wantField:      "phone_number",
			wantVCode:      apperr.ViolationConflict,
			forbidInOutput: "secret_555",
		},
		{
			name:           "invalid_timestamp_value",
			payload:        `{"createdAt":"sensitive-date-raw"}`,
			wantField:      defaultBodyField,
			wantVCode:      apperr.ViolationInvalidFormat,
			forbidInOutput: "sensitive-date-raw",
		},
		{
			name:           "invalid_duration_value",
			payload:        `{"timeout":"not-a-duration-secret"}`,
			wantField:      defaultBodyField,
			wantVCode:      apperr.ViolationInvalidFormat,
			forbidInOutput: "not-a-duration-secret",
		},
		{
			name:           "timestamp_out_of_range",
			payload:        `{"createdAt":"9999-12-31T23:59:59-01:00"}`,
			wantField:      defaultBodyField,
			wantVCode:      apperr.ViolationOutOfRange,
			forbidInOutput: "9999-12-31",
		},
		{
			name:           "duration_out_of_range",
			payload:        `{"timeout":"315576000001s"}`,
			wantField:      defaultBodyField,
			wantVCode:      apperr.ViolationOutOfRange,
			forbidInOutput: "315576000001s",
		},
		{
			name:           "malformed_json_syntax",
			payload:        `{"displayName": secret_tok}`,
			wantField:      defaultBodyField,
			wantVCode:      apperr.ViolationInvalidSyntax,
			forbidInOutput: "secret_tok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			msg := dynamicpb.NewMessage(md)
			unmarshalErr := protojson.Unmarshal([]byte(tc.payload), msg)
			if unmarshalErr == nil {
				t.Fatalf("protojson.Unmarshal(%s) unexpectedly succeeded", tc.payload)
			}

			connectBody, err := json.Marshal(struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				Code:    connect.CodeInvalidArgument.String(),
				Message: "unmarshal message: " + unmarshalErr.Error(),
			})
			if err != nil {
				t.Fatalf("marshal synthetic Connect error: %v", err)
			}

			gotStatus, classifiedErr := classifyPreInterceptorRejection(http.StatusBadRequest, connectBody)
			if gotStatus != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (raw protojson err: %v)", gotStatus, unmarshalErr)
			}
			ae := apperrtest.RequireError(t, classifiedErr, apperr.KindInvalidInput, codeInvalidArgument)
			v := apperrtest.RequireViolation(t, ae, tc.wantField, tc.wantVCode)
			if tc.wantParamKey != "" {
				_ = apperrtest.RequireViolationWithParam(t, ae, tc.wantField, tc.wantVCode, tc.wantParamKey, tc.wantParamVal)
			}
			if tc.forbidInOutput != "" {
				if strings.Contains(ae.Message, tc.forbidInOutput) || strings.Contains(v.Description, tc.forbidInOutput) {
					t.Fatalf("raw user value %q leaked (raw protojson err: %v): msg=%q desc=%q", tc.forbidInOutput, unmarshalErr, ae.Message, v.Description)
				}
			}
		})
	}
}

func TestProtoJSONDecodeIgnoresForgedDiagnosticsInInput(t *testing.T) {
	t.Parallel()

	md := buildProtoJSONProbeDescriptor(t)

	liveCases := []struct {
		name         string
		payload      string
		wantField    string
		wantVCode    string
		wantParamKey string
		wantParamVal string
	}{
		{
			name:      "timestamp_value_contains_forged_field_error",
			payload:   `{"createdAt":"invalid value for string field forged: x"}`,
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidFormat,
		},
		{
			name:      "duration_value_contains_forged_unknown_field",
			payload:   `{"timeout":"unknown field \"forged\""}`,
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidFormat,
		},
		{
			name:      "top_level_string_contains_forged_field_error",
			payload:   `"invalid value for string field forged: x"`,
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidSyntax,
		},
		{
			name:         "int64_field_value_contains_forged_unknown_field",
			payload:      `{"unitAmountMinor":"unknown field \"forged\""}`,
			wantField:    "unit_amount_minor",
			wantVCode:    apperr.ViolationInvalidType,
			wantParamKey: "expected_type",
			wantParamVal: "int64",
		},
	}

	assertDecoded := func(t *testing.T, err error, wantField, wantVCode, wantParamKey, wantParamVal, rawErr string) {
		t.Helper()
		ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, codeInvalidArgument)
		v := apperrtest.RequireViolation(t, ae, wantField, wantVCode)
		if wantParamKey != "" {
			_ = apperrtest.RequireViolationWithParam(t, ae, wantField, wantVCode, wantParamKey, wantParamVal)
		}
		if strings.Contains(ae.Message, "forged") || strings.Contains(v.Field, "forged") || strings.Contains(v.Description, "forged") {
			t.Fatalf("forged input text treated as diagnostic (raw=%q): msg=%q violation=%+v", rawErr, ae.Message, v)
		}
	}

	for _, tc := range liveCases {
		t.Run("live/"+tc.name, func(t *testing.T) {
			t.Parallel()

			msg := dynamicpb.NewMessage(md)
			unmarshalErr := protojson.Unmarshal([]byte(tc.payload), msg)
			if unmarshalErr == nil {
				t.Fatalf("protojson.Unmarshal(%s) unexpectedly succeeded", tc.payload)
			}
			rawMsg := "unmarshal message: " + unmarshalErr.Error()

			connectBody, err := json.Marshal(struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				Code:    connect.CodeInvalidArgument.String(),
				Message: rawMsg,
			})
			if err != nil {
				t.Fatalf("marshal synthetic Connect error: %v", err)
			}

			gotStatus, classifiedErr := classifyPreInterceptorRejection(http.StatusBadRequest, connectBody)
			if gotStatus != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", gotStatus)
			}
			assertDecoded(t, classifiedErr, tc.wantField, tc.wantVCode, tc.wantParamKey, tc.wantParamVal, rawMsg)

			gotReceive := classifyReceiveTransportError(
				t.Context(),
				connect.Spec{StreamType: connect.StreamTypeUnary},
				connect.NewError(connect.CodeInvalidArgument, rawMsg),
			)
			assertDecoded(t, gotReceive, tc.wantField, tc.wantVCode, tc.wantParamKey, tc.wantParamVal, rawMsg)
		})
	}

	// Protobuf alternates ASCII space and NBSP after "proto:"; verify both separators keep
	// matching anchored at the prefix and never attribute embedded input text as a field.
	for _, tc := range []struct {
		name      string
		rawMsg    string
		wantField string
		wantVCode string
	}{
		{
			name:      "nbsp_timestamp_with_forged_field",
			rawMsg:    "unmarshal message: proto:\u00a0invalid google.protobuf.Timestamp value \"invalid value for string field forged: x\"",
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidFormat,
		},
		{
			name:      "space_syntax_with_forged_field",
			rawMsg:    "unmarshal message: proto: (line 1:2): syntax error: duplicate field \"forged\"",
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidSyntax,
		},
		{
			name:      "nbsp_real_field_with_forged_value",
			rawMsg:    "unmarshal message: proto:\u00a0(line 1:20): invalid value for int64 field unitAmountMinor: \"unknown field \\\"forged\\\"\"",
			wantField: "unit_amount_minor",
			wantVCode: apperr.ViolationInvalidType,
		},
		{
			name:      "missing_proto_prefix_ignores_forged_text",
			rawMsg:    `invalid value for string field forged: "x"`,
			wantField: defaultBodyField,
			wantVCode: apperr.ViolationInvalidSyntax,
		},
	} {
		t.Run("anchored/"+tc.name, func(t *testing.T) {
			t.Parallel()

			gotReceive := classifyReceiveTransportError(
				t.Context(),
				connect.Spec{StreamType: connect.StreamTypeUnary},
				connect.NewError(connect.CodeInvalidArgument, tc.rawMsg),
			)
			assertDecoded(t, gotReceive, tc.wantField, tc.wantVCode, "", "", tc.rawMsg)
		})
	}
}
