// Package link implements the ConnectRPC and WebSocket transport for daemon links.
package link

import (
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// RegisterPublic mounts the daemon link with WebSocket enabled. The edge
// authenticates the handshake before the RPC is upgraded.
func (s *Service) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := linkv1.File_memoh_workspace_link_v1_link_proto.Services().ByName("LinkService")
	reg.MountRouter(router, sd, func(server *connect.Server) {
		linkv1connect.RegisterLinkServiceHandler(server, s)
	}, connecthttp.WithWebSocket())
}
