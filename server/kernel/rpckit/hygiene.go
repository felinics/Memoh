package rpckit

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// CodeInvalidString is the canonical apperr code returned when an inbound protobuf string contains
	// a NUL byte or malformed UTF-8.
	CodeInvalidString = "rpc.invalid_string"

	maxProtoHygieneDepth   = 64
	maxViolationMapKeySize = 64
	invalidStringMessage   = "request contains invalid NUL byte or malformed UTF-8"
	violationInvalidDesc   = "must not contain NUL bytes or malformed UTF-8"
	violationMaxDepthDesc  = "nested message depth exceeds limit"
)

type hygieneServerStream struct {
	connect.ServerStream
	ctx  context.Context
	spec connect.Spec
}

// ValidateProtoMessage recursively verifies that every populated protobuf string field
// (including nested messages, repeated lists, and map keys/values) is valid UTF-8 free of NUL bytes.
func ValidateProtoMessage(msg proto.Message) error {
	if msg == nil {
		return nil
	}
	rm := msg.ProtoReflect()
	if !rm.IsValid() {
		return nil
	}
	return validateReflectMessage(rm, "", 0)
}

func (s *hygieneServerStream) Receive(msg any) error {
	if err := s.ServerStream.Receive(msg); err != nil {
		return classifyReceiveTransportError(s.ctx, s.spec, err)
	}
	return validateInboundMessage(msg)
}

func classifyReceiveTransportError(ctx context.Context, spec connect.Spec, err error) error {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return err
	}
	if shouldDeferReceiveErrorToPreInterceptor(ctx, spec, ce) {
		return &preInterceptorReceiveError{err: ce}
	}
	switch ce.Code() {
	case connect.CodeInvalidArgument:
		return buildProtoJSONDecodeError(ce, ce.Message())
	case connect.CodeResourceExhausted:
		return apperr.Wrap(ce, apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, payloadTooLargeMessage)
	case connect.CodeUnknown:
		cause := ce.Unwrap()
		if cause == nil {
			cause = ce
		}
		return apperr.Wrap(cause, apperr.KindInternal, apperr.CodeInternalError, sanitizedInternalMsg)
	default:
		return err
	}
}

func validateInboundMessage(anyMsg any) error {
	pm, ok := anyMsg.(proto.Message)
	if !ok || pm == nil {
		return nil
	}
	return ValidateProtoMessage(pm)
}

func validateReflectMessage(m protoreflect.Message, prefix string, depth int) error {
	if !m.IsValid() {
		return nil
	}
	if depth > maxProtoHygieneDepth {
		field := prefix
		if field == "" {
			field = "request"
		}
		return apperr.FieldErrorWithParams(
			CodeInvalidString,
			invalidStringMessage,
			field,
			apperr.ViolationMaxDepth,
			violationMaxDepthDesc,
			map[string]string{"max": strconv.Itoa(maxProtoHygieneDepth)},
		)
	}
	var firstErr error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if err := validateReflectField(fd, v, joinFieldPath(prefix, string(fd.Name())), depth); err != nil {
			firstErr = err
			return false
		}
		return true
	})
	return firstErr
}

func validateReflectField(fd protoreflect.FieldDescriptor, v protoreflect.Value, path string, depth int) error {
	if fd.IsList() {
		return validateReflectList(fd, v.List(), path, depth)
	}
	if fd.IsMap() {
		return validateReflectMap(fd, v.Map(), path, depth)
	}
	return validateReflectValue(fd.Kind(), v, path, depth)
}

func validateReflectList(fd protoreflect.FieldDescriptor, list protoreflect.List, path string, depth int) error {
	kind := fd.Kind()
	if kind != protoreflect.StringKind && kind != protoreflect.MessageKind && kind != protoreflect.GroupKind {
		return nil
	}
	for i := range list.Len() {
		itemPath := path + "[" + strconv.Itoa(i) + "]"
		if err := validateReflectValue(kind, list.Get(i), itemPath, depth); err != nil {
			return err
		}
	}
	return nil
}

func validateReflectMap(fd protoreflect.FieldDescriptor, mp protoreflect.Map, path string, depth int) error {
	keyKind := fd.MapKey().Kind()
	valKind := fd.MapValue().Kind()
	checkKey := keyKind == protoreflect.StringKind
	checkVal := valKind == protoreflect.StringKind || valKind == protoreflect.MessageKind || valKind == protoreflect.GroupKind
	if !checkKey && !checkVal {
		return nil
	}
	var firstErr error
	mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
		if checkKey {
			if err := validateProtoString(k.String(), path+".key"); err != nil {
				firstErr = err
				return false
			}
		}
		if checkVal {
			entryPath := formatMapEntryPath(path, k)
			if err := validateReflectValue(valKind, mv, entryPath, depth); err != nil {
				firstErr = err
				return false
			}
		}
		return true
	})
	return firstErr
}

func validateReflectValue(kind protoreflect.Kind, v protoreflect.Value, path string, depth int) error {
	switch kind {
	case protoreflect.StringKind:
		return validateProtoString(v.String(), path)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return validateReflectMessage(v.Message(), path, depth+1)
	default:
		return nil
	}
}

func validateProtoString(s, path string) error {
	if strings.IndexByte(s, 0) < 0 && utf8.ValidString(s) {
		return nil
	}
	return apperr.FieldError(
		CodeInvalidString,
		invalidStringMessage,
		path,
		apperr.ViolationInvalidCharacters,
		violationInvalidDesc,
	)
}

func joinFieldPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func formatMapEntryPath(path string, k protoreflect.MapKey) string {
	keyStr := k.String()
	if keyStr == "" || len(keyStr) > maxViolationMapKeySize || strings.IndexByte(keyStr, 0) >= 0 || !utf8.ValidString(keyStr) {
		return path + ".value"
	}
	return path + "." + keyStr
}
