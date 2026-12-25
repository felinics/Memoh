package link_test

import (
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestOnlyAWorkspaceCredentialMayConnect(t *testing.T) {
	t.Parallel()
	for name, principal := range map[string]authctx.AuthContext{
		"tenant API key with every role permission":  authctxtest.Machine(uuid.NewV7(), uuid.NewV7(), authctx.CredentialTenantAPIKey, public.DefaultOwnerPermissions()...),
		"tenant API key holding the link permission": authctxtest.Machine(uuid.NewV7(), uuid.NewV7(), authctx.CredentialTenantAPIKey, public.PermConnect),
		"customer session with every permission":     authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), append(public.DefaultOwnerPermissions(), public.PermConnect)...),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			edge := rpckittest.NewEdgeServer(t, linktransport.NewService(nil, nil, nil, nil, linktransport.Timing{}).RegisterPublic, rpckittest.WithStaticAuth(principal))
			client := linkv1connect.NewLinkServiceClient(rpckit.NewClient(edge.Client(), edge.URL(), connecthttp.WithWebSocket()))
			stream, err := client.Connect(t.Context())
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer func() { _ = stream.Close() }()
			_ = stream.SendHeaders()
			_, err = stream.Receive()
			rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		})
	}
}
