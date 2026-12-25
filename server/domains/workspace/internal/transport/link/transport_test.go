package link_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestTheLinkIsRefusedOverHTTP2(t *testing.T) {
	t.Parallel()
	principal := authctxtest.Machine(uuid.NewV7(), uuid.NewV7(), authctx.CredentialMachine, public.PermConnect)
	edge := rpckittest.NewEdgeServer(t, linktransport.NewService(nil, nil, nil, nil, linktransport.Timing{}).RegisterPublic, rpckittest.WithStaticAuth(principal))
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := httptest.NewUnstartedServer(edge.Server.Config.Handler)
	server.Config.Protocols = &protocols
	server.Start()
	defer server.Close()
	client := linkv1connect.NewLinkServiceClient(rpckit.NewClient(&http.Client{Transport: &http.Transport{Protocols: &protocols}}, server.URL))
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.SendHeaders()
	_, err = stream.Receive()
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeInvalidInput)
}
