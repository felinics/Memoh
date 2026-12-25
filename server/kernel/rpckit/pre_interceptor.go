package rpckit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"unicode"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	maxInterceptErrorBytes     = 64 << 10
	maxExtractedFieldNameBytes = 64
	codeUnsupportedMediaType   = "http.unsupported_media_type"
	codeVersionNotSupported    = "http.version_not_supported"
	codeProcedureNotFound      = "rpc.procedure_not_found"
	codeInvalidArgument        = "rpc.invalid_argument"
	defaultBodyField           = "body"
	payloadTooLargeMessage     = "request body exceeds maximum allowed size"
)

// google.golang.org/protobuf/encoding/protojson returns unexported formatted string errors
// without structured error types or sentinels; these regexes are locked against live
// protojson.Unmarshal output in pre_interceptor_test.go so upstream wording changes fail loudly.
var (
	reProtoJSONInvalidFieldValue = regexp.MustCompile(`invalid value for ([a-z0-9_]+) field ([A-Za-z0-9_]+):`)
	reProtoJSONDuplicateField    = regexp.MustCompile(`duplicate field "([A-Za-z0-9_]+)"`)
	reProtoJSONUnknownField      = regexp.MustCompile(`unknown field "([A-Za-z0-9_]+)"`)
	reProtoJSONOneofConflict     = regexp.MustCompile(`error parsing "([A-Za-z0-9_]+)", oneof\b`)
	reProtoJSONWellKnownInvalid  = regexp.MustCompile(`invalid google\.protobuf\.(Timestamp|Duration) value`)
	reProtoJSONWellKnownRange    = regexp.MustCompile(`google\.protobuf\.(Timestamp|Duration) value out of range`)
)

type (
	connectCallStateKey struct{}
	connectCallState    struct {
		handled atomic.Bool
	}
	connectErrorInterceptWriter struct {
		w            http.ResponseWriter
		header       http.Header
		state        *connectCallState
		status       int
		buf          bytes.Buffer
		passthrough  bool
		intercepting bool
	}
	preInterceptorReceiveError struct {
		err *connect.Error
	}
)

func (e *preInterceptorReceiveError) Error() string { return e.err.Error() }
func (e *preInterceptorReceiveError) Unwrap() error { return e.err }

func withConnectCallState(ctx context.Context) (context.Context, *connectCallState) {
	st := &connectCallState{}
	return context.WithValue(ctx, connectCallStateKey{}, st), st
}

func hasConnectCallState(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	st, ok := ctx.Value(connectCallStateKey{}).(*connectCallState)
	return ok && st != nil
}

func shouldDeferReceiveErrorToPreInterceptor(ctx context.Context, spec connect.Spec, err error) bool {
	if spec.StreamType != connect.StreamTypeUnary || !hasConnectCallState(ctx) {
		return false
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok || info.Protocol != connect.ProtocolNameConnect {
		return false
	}
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return false
	}
	return ce.Code() == connect.CodeResourceExhausted || ce.Code() == connect.CodeInvalidArgument
}

func markConnectErrorHandled(ctx context.Context) {
	if ctx == nil {
		return
	}
	if st, ok := ctx.Value(connectCallStateKey{}).(*connectCallState); ok && st != nil {
		st.handled.Store(true)
	}
}

func wrapConnectHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, st := withConnectCallState(r.Context())
		rec := &connectErrorInterceptWriter{
			w:      w,
			header: make(http.Header),
			state:  st,
		}
		next.ServeHTTP(rec, r.WithContext(ctx))
		if rec.intercepting {
			if allow := rec.header.Get(httpkit.HeaderAllow); allow != "" {
				w.Header().Set(httpkit.HeaderAllow, allow)
			}
			statusOverride, err := classifyPreInterceptorRejection(rec.status, rec.buf.Bytes())
			httpkit.WriteConnectError(ctx, w, r, err, statusOverride)
		} else if !rec.passthrough {
			copyHeaders(w.Header(), rec.header)
		}
	})
}

func (c *connectErrorInterceptWriter) Header() http.Header {
	if c.passthrough {
		return c.w.Header()
	}
	return c.header
}

func (c *connectErrorInterceptWriter) WriteHeader(code int) {
	if c.passthrough {
		c.w.WriteHeader(code)
		return
	}
	if c.intercepting {
		return
	}
	c.status = code
	if code < http.StatusBadRequest || c.state.handled.Load() {
		c.passthrough = true
		copyHeaders(c.w.Header(), c.header)
		c.w.WriteHeader(code)
		return
	}
	c.intercepting = true
}

func (c *connectErrorInterceptWriter) Write(p []byte) (int, error) {
	if !c.passthrough && !c.intercepting {
		c.WriteHeader(http.StatusOK)
	}
	if c.passthrough {
		return c.w.Write(p)
	}
	if remaining := maxInterceptErrorBytes - c.buf.Len(); remaining > 0 {
		chunk := p
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		_, _ = c.buf.Write(chunk)
	}
	return len(p), nil
}

func (c *connectErrorInterceptWriter) Flush() {
	if c.passthrough {
		if f, ok := c.w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// Hijack lets a WebSocket upgrade take over the connection after it writes its 101 response through c.
func (c *connectErrorInterceptWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.w).Hijack()
	if err == nil {
		c.passthrough = true
	}
	return conn, rw, err
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func classifyPreInterceptorRejection(status int, body []byte) (int, error) {
	var raw struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		_ = json.Unmarshal(trimmed, &raw)
	}
	switch status {
	case http.StatusMethodNotAllowed:
		return http.StatusMethodNotAllowed, apperr.FieldError(httpkit.CodeMethodNotAllowed, "method not allowed", "http.method", apperr.ViolationNotAllowed, "HTTP method is not allowed")
	case http.StatusUnsupportedMediaType:
		return http.StatusUnsupportedMediaType, apperr.FieldError(codeUnsupportedMediaType, "unsupported media type", "http.content_type", apperr.ViolationNotAllowed, "media type is not supported")
	case http.StatusHTTPVersionNotSupported:
		return http.StatusHTTPVersionNotSupported, apperr.FieldError(codeVersionNotSupported, "HTTP version not supported", "http.version", apperr.ViolationNotAllowed, "HTTP version is not supported")
	case http.StatusNotFound:
		return http.StatusNotFound, apperr.New(apperr.KindNotFound, codeProcedureNotFound, "procedure not found")
	case http.StatusRequestEntityTooLarge:
		return http.StatusRequestEntityTooLarge, apperr.New(apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, payloadTooLargeMessage)
	default:
		if raw.Code == connect.CodeResourceExhausted.String() || strings.Contains(strings.ToLower(raw.Message), "max_bytes") {
			return http.StatusRequestEntityTooLarge, apperr.New(apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, payloadTooLargeMessage)
		}
		if raw.Code == connect.CodeInvalidArgument.String() || status == http.StatusBadRequest {
			return http.StatusBadRequest, buildProtoJSONDecodeError(nil, raw.Message)
		}
		if raw.Code == connect.CodeUnimplemented.String() {
			return http.StatusNotFound, apperr.New(apperr.KindNotFound, codeProcedureNotFound, "procedure not found")
		}
		return status, apperr.New(apperr.KindInternal, apperr.CodeInternalError, "internal server error")
	}
}

func buildProtoJSONDecodeError(cause error, rawMsg string) error {
	v := parseProtoJSONDecodeViolation(rawMsg)
	msg := "invalid request payload"
	if v.Field != defaultBodyField {
		msg = "invalid value for field " + v.Field
	}
	if cause != nil {
		return apperr.WrapInvalidInput(cause, codeInvalidArgument, msg, v)
	}
	return apperr.InvalidInput(codeInvalidArgument, msg, v)
}

func parseProtoJSONDecodeViolation(rawMsg string) apperr.FieldViolation {
	if m := reProtoJSONInvalidFieldValue.FindStringSubmatch(rawMsg); len(m) == 3 {
		kind := m[1]
		field := sanitizeExtractedField(m[2])
		vcode := apperr.ViolationInvalidType
		if kind == "enum" {
			vcode = apperr.ViolationInvalidEnum
		}
		return apperr.FieldViolation{
			Field:       field,
			Code:        vcode,
			Description: "invalid value for " + kind + " field",
			Params:      map[string]string{"expected_type": kind},
		}
	}
	if m := reProtoJSONDuplicateField.FindStringSubmatch(rawMsg); len(m) == 2 {
		return apperr.FieldViolation{
			Field:       sanitizeExtractedField(m[1]),
			Code:        apperr.ViolationDuplicate,
			Description: "duplicate field in request",
		}
	}
	if m := reProtoJSONUnknownField.FindStringSubmatch(rawMsg); len(m) == 2 {
		return apperr.FieldViolation{
			Field:       sanitizeExtractedField(m[1]),
			Code:        apperr.ViolationUnknownField,
			Description: "unknown field in request",
		}
	}
	if m := reProtoJSONOneofConflict.FindStringSubmatch(rawMsg); len(m) == 2 {
		return apperr.FieldViolation{
			Field:       sanitizeExtractedField(m[1]),
			Code:        apperr.ViolationConflict,
			Description: "conflicting oneof field",
		}
	}
	return parseProtoJSONWellKnownOrSyntaxViolation(rawMsg)
}

func sanitizeExtractedField(raw string) string {
	if raw == "" || len(raw) > maxExtractedFieldNameBytes {
		return defaultBodyField
	}
	snake := camelToSnake(raw)
	if snake == "" || len(snake) > maxExtractedFieldNameBytes {
		return defaultBodyField
	}
	for i := range len(snake) {
		c := snake[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return defaultBodyField
		}
	}
	return snake
}

func parseProtoJSONWellKnownOrSyntaxViolation(rawMsg string) apperr.FieldViolation {
	if m := reProtoJSONWellKnownRange.FindStringSubmatch(rawMsg); len(m) == 2 {
		return apperr.FieldViolation{
			Field:       defaultBodyField,
			Code:        apperr.ViolationOutOfRange,
			Description: strings.ToLower(m[1]) + " value is out of range",
		}
	}
	if m := reProtoJSONWellKnownInvalid.FindStringSubmatch(rawMsg); len(m) == 2 {
		return apperr.FieldViolation{
			Field:       defaultBodyField,
			Code:        apperr.ViolationInvalidFormat,
			Description: "invalid " + strings.ToLower(m[1]) + " value",
		}
	}
	return apperr.FieldViolation{
		Field:       defaultBodyField,
		Code:        apperr.ViolationInvalidSyntax,
		Description: "malformed request payload",
	}
}

func camelToSnake(s string) string {
	if s == "" {
		return defaultBodyField
	}
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
