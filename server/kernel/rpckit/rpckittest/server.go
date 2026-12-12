// Package rpckittest provides ephemeral ConnectRPC edge test servers, test authenticators,
// Connect error assertions, and synthetic Protobuf service descriptor builders for tests.
package rpckittest

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// EdgeServer wraps an ephemeral httptest.Server backed by an httpkit.Router,
// a plane-bound rpckit.ServiceRegistrar, and httpkit.EdgeMiddleware.
type EdgeServer struct {
	// Server is the underlying running httptest.Server.
	Server *httptest.Server
	// Router is the httpkit.Router where ConnectRPC and HTTP handlers are mounted.
	Router *httpkit.Router
	// Registrar is the plane-bound ServiceRegistrar tracking mounted ConnectRPC services.
	Registrar *rpckit.ServiceRegistrar
}

// Option customizes NewEdgeServer construction.
type Option func(*edgeOptions)

type edgeOptions struct {
	plane               commonv1.Plane
	authn               httpkit.Authenticator
	edgeConfig          httpkit.EdgeConfig
	logger              *slog.Logger
	otelOpts            []otelhttp.Option
	interceptors        []connect.ServerInterceptor
	useTLS              bool
	skipAnnotationCheck bool
}

// WithPlane sets the physical ConnectRPC listener plane passed to rpckit.NewRegistrar.
// Defaults to commonv1.Plane_PLANE_CUSTOMER when unset.
func WithPlane(plane commonv1.Plane) Option {
	return func(o *edgeOptions) {
		o.plane = plane
	}
}

// WithAuthenticator sets the httpkit.Authenticator passed to httpkit.EdgeMiddleware.
func WithAuthenticator(authn httpkit.Authenticator) Option {
	return func(o *edgeOptions) {
		o.authn = authn
	}
}

// WithHeaderAuth installs a HeaderAuth authenticator mapping exact header values to AuthContext principals.
func WithHeaderAuth(header string, principals map[string]authctx.AuthContext) Option {
	return WithAuthenticator(HeaderAuth(header, principals))
}

// WithStaticAuth configures httpkit.EdgeMiddleware to authenticate every request with ac.
func WithStaticAuth(ac authctx.AuthContext) Option {
	cloned := cloneAuthContext(ac)
	return WithAuthenticator(httpkit.AuthenticatorFunc(func(*http.Request) (authctx.AuthContext, error) {
		return cloneAuthContext(cloned), nil
	}))
}

// WithEdgeConfig overrides the httpkit.EdgeConfig passed to httpkit.EdgeMiddleware.
func WithEdgeConfig(cfg httpkit.EdgeConfig) Option {
	return func(o *edgeOptions) {
		o.edgeConfig = cfg
	}
}

// WithLogger sets the structured slog.Logger passed to httpkit.EdgeMiddleware for WideEvent output.
func WithLogger(logger *slog.Logger) Option {
	return func(o *edgeOptions) {
		o.logger = logger
	}
}

// WithOTelOptions appends otelhttp options passed to httpkit.EdgeMiddleware.
func WithOTelOptions(opts ...otelhttp.Option) Option {
	return func(o *edgeOptions) {
		o.otelOpts = append(o.otelOpts, opts...)
	}
}

// WithInterceptors appends ConnectRPC server interceptors passed to rpckit.NewRegistrar.
// ServiceRegistrar.ServerInterceptors automatically appends rpckit.NewAuthInterceptor,
// so callers should not register a second auth interceptor.
func WithInterceptors(interceptors ...connect.ServerInterceptor) Option {
	return func(o *edgeOptions) {
		o.interceptors = append(o.interceptors, interceptors...)
	}
}

// WithTLS starts the underlying httptest.Server with StartTLS instead of plain HTTP.
func WithTLS() Option {
	return func(o *edgeOptions) {
		o.useTLS = true
	}
}

// WithoutAnnotationCheck skips the default reg.ValidateAllAnnotated assertion in NewEdgeServer.
func WithoutAnnotationCheck() Option {
	return func(o *edgeOptions) {
		o.skipAnnotationCheck = true
	}
}

// HeaderAuth returns an httpkit.Authenticator that resolves principals by exact HTTP header value.
// When header is empty, httpkit.HeaderAuthorization is used. Requests with a missing or unknown
// header value resolve to authctx.PlaneAnonymous so public procedures succeed while authenticated
// procedures fail closed with connect.CodeUnauthenticated.
func HeaderAuth(header string, principals map[string]authctx.AuthContext) httpkit.Authenticator {
	headerName := strings.TrimSpace(header)
	if headerName == "" {
		headerName = httpkit.HeaderAuthorization
	}
	table := make(map[string]authctx.AuthContext, len(principals))
	for k, ac := range principals {
		table[k] = cloneAuthContext(ac)
	}
	return httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		if r == nil {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		val := r.Header.Get(headerName)
		if val == "" {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		if ac, ok := table[val]; ok {
			return cloneAuthContext(ac), nil
		}
		return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
	})
}

// NewEdgeServer constructs and starts an EdgeServer backed by rpckit.NewRegistrar, httpkit.NewRouter,
// and httpkit.EdgeMiddleware. It defaults to commonv1.Plane_PLANE_CUSTOMER and httpkit.DefaultEdgeConfig(),
// invokes mount when non-nil, verifies reg.ValidateAllAnnotated unless WithoutAnnotationCheck is provided,
// and binds server shutdown to tb via httptest.NewTestServer.
func NewEdgeServer(
	tb testing.TB,
	mount func(reg *rpckit.ServiceRegistrar, router *httpkit.Router),
	opts ...Option,
) *EdgeServer {
	tb.Helper()

	cfg := edgeOptions{
		plane:      commonv1.Plane_PLANE_CUSTOMER,
		edgeConfig: httpkit.DefaultEdgeConfig(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	reg := rpckit.NewRegistrar(cfg.plane, cfg.interceptors...)
	router := httpkit.NewRouter()
	if mount != nil {
		mount(reg, router)
	}
	if !cfg.skipAnnotationCheck {
		if err := reg.ValidateAllAnnotated(); err != nil {
			tb.Fatalf("rpckittest: service annotations invalid: %v", err)
		}
	}

	handler := httpkit.EdgeMiddleware(router, cfg.edgeConfig, cfg.authn, cfg.logger, cfg.otelOpts...)
	srv := httptest.NewTestServer(tb, handler)
	if cfg.useTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}

	return &EdgeServer{
		Server:    srv,
		Router:    router,
		Registrar: reg,
	}
}

// URL returns the base URL of the running test server.
func (s *EdgeServer) URL() string {
	return s.Server.URL
}

// Client returns an HTTP client configured to talk to the running test server.
func (s *EdgeServer) Client() *http.Client {
	return s.Server.Client()
}

// ConnectClient returns a ConnectRPC v2 *connect.Client targeting the running test server.
func (s *EdgeServer) ConnectClient(opts ...connecthttp.Option) *connect.Client {
	return rpckit.NewClient(s.Client(), s.URL(), opts...)
}

func cloneAuthContext(ac authctx.AuthContext) authctx.AuthContext {
	ac.Permissions = slices.Clone(ac.Permissions)
	return ac
}
