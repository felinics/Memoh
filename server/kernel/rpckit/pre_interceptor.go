package rpckit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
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
	reProtoJSONPrefix            = regexp.MustCompile(`^unmarshal message: proto:[ \x{a0}]+(?:\(line [0-9]+:[0-9]+\): )?`)
	reProtoJSONInvalidFieldValue = regexp.MustCompile(`^invalid value for ([a-z0-9_]+) field ([A-Za-z0-9_]+):`)
	reProtoJSONWellKnownInvalid  = regexp.MustCompile(`^invalid google\.protobuf\.(Timestamp|Duration) value`)
	reProtoJSONWellKnownRange    = regexp.MustCompile(`^google\.protobuf\.(Timestamp|Duration) value out of range`)
	protoJSONFieldErrors         = [...]struct {
		pattern           *regexp.Regexp
		code, description string
	}{
		{regexp.MustCompile(`^duplicate field "([A-Za-z0-9_]+)"`), apperr.ViolationDuplicate, "duplicate field in request"},
		{regexp.MustCompile(`^unknown field "([A-Za-z0-9_]+)"`), apperr.ViolationUnknownField, "unknown field in request"},
		{regexp.MustCompile(`^error parsing "([A-Za-z0-9_]+)", oneof\b`), apperr.ViolationConflict, "conflicting oneof field"},
	}
)

type (
	connectCallStateKey struct{}
	connectCallState    struct {
		handled atomic.Bool
	}
	connectErrorInterceptWriter struct {
		w         http.ResponseWriter
		header    http.Header // nil once the underlying writer owns the response
		state     *connectCallState
		rejection int // nonzero only while buffering an unhandled error
		buf       bytes.Buffer
	}
	preInterceptorReceiveError struct {
		err *connect.Error
	}
)

func (e *preInterceptorReceiveError) Error() string { return e.err.Error() }
func (e *preInterceptorReceiveError) Unwrap() error { return e.err }

func callState(ctx context.Context) *connectCallState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(connectCallStateKey{}).(*connectCallState)
	return st
}

func shouldDeferReceiveErrorToPreInterceptor(ctx context.Context, spec connect.Spec, code connect.Code) bool {
	if spec.StreamType != connect.StreamTypeUnary || callState(ctx) == nil {
		return false
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	return ok && info.Protocol == connect.ProtocolNameConnect &&
		(code == connect.CodeResourceExhausted || code == connect.CodeInvalidArgument)
}

func markConnectErrorHandled(ctx context.Context) {
	if st := callState(ctx); st != nil {
		st.handled.Store(true)
	}
}

func wrapConnectHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &connectErrorInterceptWriter{w: w, header: make(http.Header), state: &connectCallState{}}
		ctx := context.WithValue(r.Context(), connectCallStateKey{}, rec.state)
		next.ServeHTTP(rec, r.WithContext(ctx))
		if rec.header == nil {
			return
		}
		if rec.rejection == 0 {
			copyHeaders(w.Header(), rec.header)
			return
		}
		if allow := rec.header.Get(httpkit.HeaderAllow); allow != "" {
			w.Header().Set(httpkit.HeaderAllow, allow)
		}
		status, err := classifyPreInterceptorRejection(rec.rejection, rec.buf.Bytes())
		httpkit.WriteConnectError(ctx, w, r, err, status)
	})
}

func (c *connectErrorInterceptWriter) Header() http.Header {
	if c.header == nil {
		return c.w.Header()
	}
	return c.header
}

func (c *connectErrorInterceptWriter) WriteHeader(code int) {
	if c.rejection != 0 {
		return
	}
	if c.header != nil && code >= http.StatusBadRequest && !c.state.handled.Load() {
		c.rejection = code
		return
	}
	if c.header != nil {
		copyHeaders(c.w.Header(), c.header)
		c.header = nil
	}
	c.w.WriteHeader(code)
}

func (c *connectErrorInterceptWriter) Write(p []byte) (int, error) {
	if c.rejection != 0 {
		_, _ = c.buf.Write(p[:min(len(p), maxInterceptErrorBytes-c.buf.Len())])
		return len(p), nil
	}
	if c.header != nil {
		c.WriteHeader(http.StatusOK)
	}
	return c.w.Write(p)
}

func (c *connectErrorInterceptWriter) Flush() {
	if f, ok := c.w.(http.Flusher); ok && c.header == nil {
		f.Flush()
	}
}

// Hijack lets a WebSocket upgrade take over the connection after it writes its 101 response through c.
func (c *connectErrorInterceptWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.w).Hijack()
	if err == nil {
		c.header, c.rejection = nil, 0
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
	switch status {
	case http.StatusMethodNotAllowed:
		return http.StatusMethodNotAllowed, apperr.FieldError(httpkit.CodeMethodNotAllowed, "method not allowed", "http.method", apperr.ViolationNotAllowed, "HTTP method is not allowed")
	case http.StatusUnsupportedMediaType:
		return http.StatusUnsupportedMediaType, apperr.FieldError(codeUnsupportedMediaType, "unsupported media type", "http.content_type", apperr.ViolationNotAllowed, "media type is not supported")
	case http.StatusHTTPVersionNotSupported:
		return http.StatusHTTPVersionNotSupported, apperr.FieldError(codeVersionNotSupported, "HTTP version not supported", "http.version", apperr.ViolationNotAllowed, "HTTP version is not supported")
	case http.StatusNotFound:
		return http.StatusNotFound, apperr.New(apperr.KindNotFound, codeProcedureNotFound, "procedure not found")
	}
	var raw struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(bytes.TrimSpace(body), &raw)
	switch {
	case status == http.StatusRequestEntityTooLarge || raw.Code == connect.CodeResourceExhausted.String() || strings.Contains(strings.ToLower(raw.Message), "max_bytes"):
		return http.StatusRequestEntityTooLarge, apperr.New(apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, payloadTooLargeMessage)
	case raw.Code == connect.CodeInvalidArgument.String() || status == http.StatusBadRequest:
		return http.StatusBadRequest, buildProtoJSONDecodeError(raw.Message)
	case raw.Code == connect.CodeUnimplemented.String():
		return http.StatusNotFound, apperr.New(apperr.KindNotFound, codeProcedureNotFound, "procedure not found")
	default:
		return status, apperr.New(apperr.KindInternal, apperr.CodeInternalError, "internal server error")
	}
}

func buildProtoJSONDecodeError(rawMsg string) error {
	v := parseProtoJSONDecodeViolation(rawMsg)
	msg := "invalid request payload"
	if v.Field != defaultBodyField {
		msg = "invalid value for field " + v.Field
	}
	return apperr.InvalidInput(codeInvalidArgument, msg, v)
}

func parseProtoJSONDecodeViolation(rawMsg string) apperr.FieldViolation {
	// A quoted input value can itself contain a convincing diagnostic.
	prefix := reProtoJSONPrefix.FindString(rawMsg)
	if prefix == "" {
		return parseProtoJSONWellKnownOrSyntaxViolation("")
	}
	rawMsg = rawMsg[len(prefix):]
	if m := reProtoJSONInvalidFieldValue.FindStringSubmatch(rawMsg); len(m) == 3 {
		kind := m[1]
		vcode := apperr.ViolationInvalidType
		if kind == "enum" {
			vcode = apperr.ViolationInvalidEnum
		}
		return apperr.FieldViolation{
			Field:       camelToSnake(m[2]),
			Code:        vcode,
			Description: "invalid value for " + kind + " field",
			Params:      map[string]string{"expected_type": kind},
		}
	}
	for _, rule := range protoJSONFieldErrors {
		if m := rule.pattern.FindStringSubmatch(rawMsg); m != nil {
			return apperr.FieldViolation{Field: camelToSnake(m[1]), Code: rule.code, Description: rule.description}
		}
	}
	return parseProtoJSONWellKnownOrSyntaxViolation(rawMsg)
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

// The diagnostic patterns capture only ASCII identifier characters.
func camelToSnake(s string) string {
	if s == "" || len(s) > maxExtractedFieldNameBytes {
		return defaultBodyField
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range s {
		if i > 0 && unicode.IsUpper(r) {
			prev := rune(s[i-1])
			nextLower := i+1 < len(s) && unicode.IsLower(rune(s[i+1]))
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || unicode.IsUpper(prev) && nextLower {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	if b.Len() > maxExtractedFieldNameBytes {
		return defaultBodyField
	}
	return b.String()
}
