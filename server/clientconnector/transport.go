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
	// Cover downstream spawn/file timeouts (10s/15s) and two sequential pipe reads.
	defaultCallTimeout = 30 * time.Second
)

type handler struct {
	operations sessionpub.WorkspaceOperations
	issuer     sessionpub.WorkspaceConnectIssuer
}

// Client combines the dedicated worker ports without exposing the underlying RPC client.
type Client interface {
	sessionpub.WorkspaceOperations
	IssueConnectCommand(context.Context, sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error)
}

type client struct {
	rpc operationsv1connect.WorkspaceOperationsServiceClient
}

// Mount uses the connector's dedicated workload-authenticated registrar.
func Mount(reg *rpckit.ServiceRegistrar, router *httpkit.Router, svc sessionpub.WorkspaceOperations, issuer sessionpub.WorkspaceConnectIssuer) {
	if reg.Plane() != commonv1.Plane_PLANE_INTERNAL || svc == nil {
		return
	}
	sd := operationsv1.File_memoh_workspace_operations_v1_workspace_operations_proto.Services().ByName("WorkspaceOperationsService")
	reg.MountRouter(router, sd, func(server *connect.Server) {
		operationsv1connect.RegisterWorkspaceOperationsServiceHandler(server, handler{operations: svc, issuer: issuer})
	}, codecs(), connecthttp.WithReadMaxBytes(requestMaxBytes), connecthttp.WithSendMaxBytes(responseMaxBytes))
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
func NewClient(baseURL string, secret config.Secret, transport *http.Transport) Client {
	rpcCfg := rpckit.DefaultClientConfig(baseURL)
	rpcCfg.SharedSecret = secret
	rpcCfg.DefaultCallTimeout = defaultCallTimeout
	rpc := rpckit.NewClientWithInterceptors(newHTTPClient(transport), baseURL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(rpcCfg)},
		codecs(), connecthttp.WithSendMaxBytes(requestMaxBytes), connecthttp.WithReadMaxBytes(responseMaxBytes))
	return client{rpc: operationsv1connect.NewWorkspaceOperationsServiceClient(rpc)}
}
