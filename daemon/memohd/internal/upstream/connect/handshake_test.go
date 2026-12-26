package connect_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/connect"
)

// silentServer accepts the link and never sends a Welcome.
type silentServer struct {
	linkv1connect.UnimplementedLinkServiceHandler
}

// Connect implements linkv1connect.LinkServiceHandler.
func (silentServer) Connect(_ context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	for {
		if _, err := stream.Receive(); err != nil {
			return err
		}
	}
}

func TestDialGivesUpOnASilentServer(t *testing.T) {
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, silentServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dialer := upstreamconnect.NewDialer(connectrpc.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithWebSocket())), "wrk_a")
	dialer.SetHandshakeTimeout(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		_, err := dialer.Dial(t.Context(), "instance")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "too long") {
			t.Fatalf("Dial = %v, want a handshake timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Dial kept waiting for the Welcome")
	}
}
