package clikit

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
)

const (
	headerAuthorization = "Authorization"
	headerUserAgent     = "User-Agent"
	headerRequestID     = "X-Request-ID"
	headerTraceID       = "X-Trace-Id"
	defaultRPCTimeout   = 60 * time.Second
	defaultReadMaxBytes = 32 << 20

	errCodeGeneric = "error"
	errCodeUsage   = "usage"
	errCodeConfig  = "config"
)

// ClientConfig configures an RPC client.
type ClientConfig struct {
	// BaseURL is the server origin, for example http://127.0.0.1:18080.
	BaseURL string
	// Token is sent as a Bearer credential when non-empty.
	Token string
	// Headers are injected into every request.
	Headers map[string]string
	// UserAgent overrides the User-Agent header when non-empty.
	UserAgent string
	// Timeout bounds every HTTP exchange; zero selects a 60 second default.
	Timeout time.Duration
	// Transport overrides the underlying round tripper (tests).
	Transport http.RoundTripper
}

// ResponseMeta records correlation identifiers from the most recent HTTP response.
type ResponseMeta struct {
	// RequestID is the X-Request-Id response header.
	RequestID string `json:"request_id,omitempty"`
	// TraceID is the X-Trace-Id response header.
	TraceID string `json:"trace_id,omitempty"`
	// Status is the HTTP status code.
	Status int `json:"status,omitempty"`
}

// RPC bundles a ConnectRPC client and an HTTP client sharing header injection and response
// metadata capture.
type RPC struct {
	conn       *connect.Client
	httpClient *http.Client
	recorder   *metaRecorder
	baseURL    string
}

type metaRecorder struct {
	mu   sync.Mutex
	meta ResponseMeta
}

type headerTransport struct {
	next     http.RoundTripper
	headers  map[string]string
	recorder *metaRecorder
}

// FieldViolation is a rejected request field reported by the server.
type FieldViolation struct {
	// Field is the request field path.
	Field string `json:"field"`
	// Code is the machine-readable failure token.
	Code string `json:"code,omitempty"`
	// Description is the human-readable explanation.
	Description string `json:"description,omitempty"`
}

// ErrorReport is the structured representation of a command failure.
type ErrorReport struct {
	// Code is the ConnectRPC code name or a local category (usage, config, error).
	Code string `json:"code"`
	// Message is the human-readable error message.
	Message string `json:"message"`
	// Reason is the stable server error code from the error detail.
	Reason string `json:"reason,omitempty"`
	// FieldViolations lists rejected request fields.
	FieldViolations []FieldViolation `json:"field_violations,omitempty"`
	// Retryable reports whether the server marked the failure retryable.
	Retryable bool `json:"retryable,omitempty"`
	// RetryAfterMS is the server retry hint in milliseconds.
	RetryAfterMS int64 `json:"retry_after_ms,omitempty"`
	// RequestID is the server request correlation identifier.
	RequestID string `json:"request_id,omitempty"`
	// TraceID is the distributed trace identifier.
	TraceID string `json:"trace_id,omitempty"`
	// ExitCode is the process exit code.
	ExitCode int `json:"exit_code"`
}

// NewRPC validates cfg and constructs an RPC client.
func NewRPC(cfg ClientConfig) (*RPC, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, Configf("invalid server URL %q (want http(s)://host:port)", cfg.BaseURL)
	}
	inner := cfg.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	rec := &metaRecorder{}
	headers := maps.Clone(cfg.Headers)
	if headers == nil {
		headers = map[string]string{}
	}
	if cfg.Token != "" {
		headers[headerAuthorization] = "Bearer " + cfg.Token
	}
	if cfg.UserAgent != "" {
		headers[headerUserAgent] = cfg.UserAgent
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultRPCTimeout
	}
	hc := &http.Client{
		Timeout:   timeout,
		Transport: &headerTransport{next: inner, headers: headers, recorder: rec},
	}
	conn := connect.NewClient(connecthttp.NewTransport(hc, base, connecthttp.WithReadMaxBytes(defaultReadMaxBytes)))
	return &RPC{conn: conn, httpClient: hc, recorder: rec, baseURL: base}, nil
}

// Conn returns the shared ConnectRPC client for generated service constructors.
func (r *RPC) Conn() *connect.Client { return r.conn }

// HTTPClient returns the header-injecting HTTP client for non-RPC requests to the server.
func (r *RPC) HTTPClient() *http.Client { return r.httpClient }

// BaseURL returns the normalized server origin.
func (r *RPC) BaseURL() string { return r.baseURL }

// LastResponse returns correlation metadata from the most recent response.
func (r *RPC) LastResponse() ResponseMeta {
	if r == nil {
		return ResponseMeta{}
	}
	return r.recorder.get()
}

func (m *metaRecorder) set(meta ResponseMeta) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.meta = meta
}

func (m *metaRecorder) get() ResponseMeta {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.meta
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range t.headers {
		if v != "" && clone.Header.Get(k) == "" {
			clone.Header.Set(k, v)
		}
	}
	resp, err := t.next.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	t.recorder.set(ResponseMeta{
		RequestID: resp.Header.Get(headerRequestID),
		TraceID:   resp.Header.Get(headerTraceID),
		Status:    resp.StatusCode,
	})
	return resp, nil
}

// NewErrorReport builds an ErrorReport from err and the most recent response metadata.
func NewErrorReport(err error, meta ResponseMeta) ErrorReport {
	rep := ErrorReport{Code: errCodeGeneric, Message: err.Error(), ExitCode: ExitCode(err), RequestID: meta.RequestID, TraceID: meta.TraceID}
	if _, ok := errors.AsType[*UsageError](err); ok {
		rep.Code = errCodeUsage
	}
	if _, ok := errors.AsType[*ConfigError](err); ok {
		rep.Code = errCodeConfig
	}
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		if rep.Code == errCodeUsage || rep.Code == errCodeConfig {
			rep.RequestID, rep.TraceID = "", ""
		}
		return rep
	}
	rep.Code = ce.Code().String()
	rep.Message = ce.Message()
	if detail, found := errorDetail(ce); found {
		rep.Reason = detail.GetCode()
		rep.Retryable = detail.GetRetryable()
		rep.RetryAfterMS = detail.GetRetryAfterMs()
		if detail.GetRequestId() != "" {
			rep.RequestID = detail.GetRequestId()
		}
		if detail.GetTraceId() != "" {
			rep.TraceID = detail.GetTraceId()
		}
		for _, fv := range detail.GetFieldViolations() {
			rep.FieldViolations = append(rep.FieldViolations, FieldViolation{Field: fv.GetField(), Code: fv.GetCode(), Description: fv.GetDescription()})
		}
	}
	return rep
}

func errorDetail(ce *connect.Error) (*commonv1.ErrorDetail, bool) {
	for _, d := range ce.Details() {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		if err != nil {
			continue
		}
		if ed, ok := msg.(*commonv1.ErrorDetail); ok {
			return ed, true
		}
	}
	return nil, false
}

// WriteError writes err to w as a structured JSON document (FormatJSON) or as human-readable text.
func WriteError(w io.Writer, err error, meta ResponseMeta, format Format) {
	rep := NewErrorReport(err, meta)
	if format == FormatJSON {
		_ = WriteJSON(w, map[string]ErrorReport{"error": rep})
		return
	}
	var b strings.Builder
	b.WriteString("error: ")
	if rep.Code != errCodeGeneric && rep.Code != errCodeUsage && rep.Code != errCodeConfig {
		fmt.Fprintf(&b, "[%s] ", rep.Code)
	}
	b.WriteString(rep.Message)
	if rep.Reason != "" {
		fmt.Fprintf(&b, " (%s)", rep.Reason)
	}
	b.WriteString("\n")
	for _, fv := range rep.FieldViolations {
		fmt.Fprintf(&b, "  - %s: %s", fv.Field, fv.Description)
		if fv.Code != "" {
			fmt.Fprintf(&b, " [%s]", fv.Code)
		}
		b.WriteString("\n")
	}
	if rep.RequestID != "" || rep.TraceID != "" {
		fmt.Fprintf(&b, "  (request_id=%s, trace_id=%s)\n", orDash(rep.RequestID), orDash(rep.TraceID))
	}
	_, _ = io.WriteString(w, b.String())
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
