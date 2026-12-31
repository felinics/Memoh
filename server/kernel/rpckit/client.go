package rpckit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/otelconnect"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// DefaultClientReadMaxBytes bounds inbound RPC response payloads on ConnectRPC clients built via
	// NewClient / NewClientWithInterceptors (32 MiB — large enough for bulk compliance exports while
	// still guarding against unbounded response allocations and gzip bombs). Callers may override per
	// client by passing connecthttp.WithReadMaxBytes(...).
	DefaultClientReadMaxBytes = 32 << 20

	defaultClientCallTimeout = 5 * time.Second
)

// ClientConfig configures outbound ConnectRPC clients dialing internal control-plane or gateway services.
type ClientConfig struct {
	// BaseURL is the target internal ConnectRPC server URL.
	BaseURL string `json:"base_url"`
	// SharedSecret supplies the internal workload authentication token sent on outbound RPCs.
	SharedSecret config.Secret `json:"shared_secret,omitzero"`
	// DefaultCallTimeout applies a bounded deadline when callers invoke RPCs without one.
	DefaultCallTimeout time.Duration `json:"default_call_timeout"`
	// HTTP configures timeouts and connection pooling for the underlying HTTP client.
	HTTP httpclient.Config `json:"http"`
}

type timeoutClientStream struct {
	connect.ClientStream
	cancel context.CancelFunc
}

// DefaultClientConfig returns production-safe outbound ConnectRPC client defaults for baseURL.
func DefaultClientConfig(baseURL string) ClientConfig {
	return ClientConfig{
		BaseURL:            baseURL,
		DefaultCallTimeout: defaultClientCallTimeout,
		HTTP:               httpclient.DefaultTrustedConfig(),
	}
}

// NewHTTPClient constructs a timeout-bounded outbound *http.Client from cfg.HTTP.
func NewHTTPClient(cfg ClientConfig) *http.Client {
	return httpclient.NewTrusted(cfg.HTTP)
}

// NewClient constructs a ConnectRPC v2 *connect.Client backed by connecthttp.NewTransport targeting baseURL
// with DefaultClientReadMaxBytes applied (overridable via connecthttp.WithReadMaxBytes in opts).
// Multiple generated service clients may share the returned *connect.Client.
func NewClient(httpClient connecthttp.HTTPClient, baseURL string, opts ...connecthttp.Option) *connect.Client {
	return NewClientWithInterceptors(httpClient, baseURL, nil, opts...)
}

// NewClientWithInterceptors constructs a ConnectRPC v2 *connect.Client over HTTP with client interceptors
// and DefaultClientReadMaxBytes applied (overridable via connecthttp.WithReadMaxBytes in opts).
func NewClientWithInterceptors(
	httpClient connecthttp.HTTPClient,
	baseURL string,
	interceptors []connect.ClientInterceptor,
	opts ...connecthttp.Option,
) *connect.Client {
	transportOpts := make([]connecthttp.Option, 0, len(opts)+1)
	transportOpts = append(transportOpts, connecthttp.WithReadMaxBytes(DefaultClientReadMaxBytes))
	transportOpts = append(transportOpts, opts...)
	return connect.NewClient(connecthttp.NewTransport(httpClient, baseURL, transportOpts...), interceptors...)
}

// NewClientInterceptor constructs an outbound ConnectRPC ClientInterceptor that applies DefaultCallTimeout when absent,
// injects the internal workload token header, and instruments Unary & Streaming calls via otelconnect.
func NewClientInterceptor(cfg ClientConfig, otelOpts ...otelconnect.Option) connect.ClientInterceptor {
	otelInt, err := otelconnect.NewClientInterceptor(otelOpts...)
	if err != nil {
		panic(fmt.Sprintf("rpckit: create client OTel interceptor: %v", err))
	}
	token := cfg.SharedSecret.ExposeSecret()
	defaultTimeout := cfg.DefaultCallTimeout
	return func(next connect.ClientFunc) connect.ClientFunc {
		next = otelInt(next)
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			var cancel context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline && defaultTimeout > 0 {
				ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
			}
			ctx = injectClientCallHeaders(ctx, token)
			stream, callErr := next(ctx, spec)
			if callErr != nil {
				if cancel != nil {
					cancel()
				}
				return nil, callErr
			}
			if cancel == nil {
				return stream, nil
			}
			return &timeoutClientStream{
				ClientStream: stream,
				cancel:       cancel,
			}, nil
		}
	}
}

func injectClientCallHeaders(ctx context.Context, token string) context.Context {
	reqID := telemetry.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = httpkit.RequestMetaFromContext(ctx).RequestID
	}
	if token == "" && reqID == "" {
		return ctx
	}
	info, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		ctx, info = connect.NewClientContext(ctx)
	}
	if token != "" {
		info.RequestHeader().Set(internalTokenHeader, token)
	}
	if reqID != "" && info.RequestHeader().Get(httpkit.HeaderRequestID) == "" {
		info.RequestHeader().Set(httpkit.HeaderRequestID, reqID)
	}
	return ctx
}

// Validate enforces target URL, default call deadline, and outbound HTTP transport bounds.
func (c ClientConfig) Validate() error {
	var errs []error
	trimmedURL := strings.TrimSpace(c.BaseURL)
	if trimmedURL == "" {
		errs = append(errs, errors.New("rpckit: base_url is required"))
	} else {
		u, err := url.Parse(trimmedURL)
		if err != nil || u.Host == "" || (u.Scheme != httpkit.SchemeHTTP && u.Scheme != httpkit.SchemeHTTPS) {
			errs = append(errs, fmt.Errorf("rpckit: base_url %q must be a valid http:// or https:// URL", c.BaseURL))
		}
	}
	if c.DefaultCallTimeout <= 0 {
		errs = append(errs, errors.New("rpckit: default_call_timeout must be positive"))
	}
	errs = append(errs, c.HTTP.Validate())
	return errors.Join(errs...)
}

func (s *timeoutClientStream) SendHeaders() error {
	err := s.ClientStream.SendHeaders()
	if err != nil {
		s.cancel()
	}
	return err
}

func (s *timeoutClientStream) Send(msg any) error {
	err := s.ClientStream.Send(msg)
	// io.EOF means the server already ended the call; Receive still has to read its error.
	if err != nil && !errors.Is(err, io.EOF) {
		s.cancel()
	}
	return err
}

func (s *timeoutClientStream) CloseSend() error {
	err := s.ClientStream.CloseSend()
	if err != nil {
		s.cancel()
	}
	return err
}

func (s *timeoutClientStream) Receive(msg any) error {
	err := s.ClientStream.Receive(msg)
	if err != nil {
		s.cancel()
	}
	return err
}

func (s *timeoutClientStream) Close() error {
	err := s.ClientStream.Close()
	s.cancel()
	return err
}
