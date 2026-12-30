// Package clientconnector transports worker requests to the internal connector.
package clientconnector

import (
	"context"
	"net/http"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	requestMaxBytes = 4096
	// Cover 128 KiB of JSON-escaped project context plus metadata, pipe output, and echoed target.
	responseMaxBytes = 4 << 20
	// Match the daemon's 4 MiB ACP JSON-RPC line cap with envelope slack for protobuf framing.
	acpMaxLineBytes    = 4 << 20
	acpMessageMaxBytes = acpMaxLineBytes + 4096
	// Cover downstream spawn/file timeouts (10s/15s) and two sequential pipe reads.
	defaultCallTimeout = 30 * time.Second
	// Bound opening the stream, sending init, and receiving ready.
	acpOpenTimeout = 30 * time.Second
	// Keep long-lived ACP streams free of the unary timeout while still satisfying internal deadlines.
	acpStreamMaxLifetime = 24 * time.Hour
	acpCloseTimeout      = 3 * time.Second
)

// MountOption configures optional services exposed by Mount.
type MountOption func(*handler)

// ClientOption configures optional transports used by NewClient.
type ClientOption func(*clientOptions)

// Client combines the dedicated worker ports without exposing the underlying RPC client.
type Client interface {
	sessionpub.WorkspaceOperations
	sessionpub.ACPBridge
	IssueConnectCommand(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error)
}

type clientOptions struct {
	streamTransport *http.Transport
}

type handler struct {
	operations sessionpub.WorkspaceOperations
	issuer     sessionpub.WorkspaceConnectIssuer
	acpBridge  sessionpub.ACPBridge
}

type client struct {
	rpc       operationsv1connect.WorkspaceOperationsServiceClient
	streamRPC operationsv1connect.WorkspaceOperationsServiceClient
}

// WithACPBridge attaches the connector-side ACP bridge implementation for OpenACP streams.
func WithACPBridge(bridge sessionpub.ACPBridge) MountOption {
	return func(h *handler) {
		h.acpBridge = bridge
	}
}

// WithStreamTransport supplies a dedicated HTTP/2 (or dev loopback h2c) transport for OpenACP streams.
func WithStreamTransport(transport *http.Transport) ClientOption {
	return func(o *clientOptions) {
		o.streamTransport = transport
	}
}

// Mount uses the connector's dedicated workload-authenticated registrar.
func Mount(reg *rpckit.ServiceRegistrar, router *httpkit.Router, svc sessionpub.WorkspaceOperations, issuer sessionpub.WorkspaceConnectIssuer, opts ...MountOption) {
	if reg.Plane() != commonv1.Plane_PLANE_INTERNAL || svc == nil {
		return
	}
	h := handler{operations: svc, issuer: issuer}
	for _, opt := range opts {
		if opt != nil {
			opt(&h)
		}
	}
	sd := operationsv1.File_memoh_workspace_operations_v1_workspace_operations_proto.Services().ByName("WorkspaceOperationsService")
	reg.MountRouter(router, sd, func(server *connect.Server) {
		operationsv1connect.RegisterWorkspaceOperationsServiceHandler(server, h)
	}, codecs(), serverMessageLimits())
}

func serverMessageLimits() connecthttp.Option {
	return connecthttp.WithConditionalOptions(func(spec connect.Spec) []connecthttp.Option {
		if spec.Procedure == operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure {
			return []connecthttp.Option{
				connecthttp.WithReadMaxBytes(acpMessageMaxBytes),
				connecthttp.WithSendMaxBytes(acpMessageMaxBytes),
			}
		}
		return []connecthttp.Option{
			connecthttp.WithReadMaxBytes(requestMaxBytes),
			connecthttp.WithSendMaxBytes(responseMaxBytes),
		}
	})
}

func clientMessageLimits() connecthttp.Option {
	return connecthttp.WithConditionalOptions(func(spec connect.Spec) []connecthttp.Option {
		if spec.Procedure == operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure {
			return []connecthttp.Option{
				connecthttp.WithSendMaxBytes(acpMessageMaxBytes),
				connecthttp.WithReadMaxBytes(acpMessageMaxBytes),
			}
		}
		return []connecthttp.Option{
			connecthttp.WithSendMaxBytes(requestMaxBytes),
			connecthttp.WithReadMaxBytes(responseMaxBytes),
		}
	})
}

func codecs() connecthttp.Option {
	// The default JSON codec silently drops unknown fields before validation.
	jsonCodec := connectproto.NewJSONCodec()
	jsonCodec.UnmarshalOptions.DiscardUnknown = false
	return connecthttp.WithCodecs(connectproto.NewBinaryCodec(), jsonCodec)
}

func newHTTPClient(transport *http.Transport) *http.Client {
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// NewClient uses a validated private origin and a single-use, proxy-free transport.
func NewClient(baseURL string, secret config.Secret, transport *http.Transport, opts ...ClientOption) Client {
	var cfg clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	rpcCfg := rpckit.DefaultClientConfig(baseURL)
	rpcCfg.SharedSecret = secret
	rpcCfg.DefaultCallTimeout = defaultCallTimeout
	rpc := rpckit.NewClientWithInterceptors(newHTTPClient(transport), baseURL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(rpcCfg)},
		codecs(), clientMessageLimits())
	var streamRPC operationsv1connect.WorkspaceOperationsServiceClient
	if cfg.streamTransport != nil {
		streamCfg := rpckit.DefaultClientConfig(baseURL)
		streamCfg.SharedSecret = secret
		// Do not apply the unary 30s deadline to long-lived OpenACP streams.
		streamCfg.DefaultCallTimeout = 0
		sRPC := rpckit.NewClientWithInterceptors(newHTTPClient(cfg.streamTransport), baseURL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(streamCfg)},
			codecs(), clientMessageLimits())
		streamRPC = operationsv1connect.NewWorkspaceOperationsServiceClient(sRPC)
	}
	return client{rpc: operationsv1connect.NewWorkspaceOperationsServiceClient(rpc), streamRPC: streamRPC}
}
