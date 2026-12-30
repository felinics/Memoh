package cliapp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const maxPairingResponseBytes = 64 << 10

var errEnrollmentRefused = errors.New("the setup code was rejected. Generate a new code in Settings > Workspaces > Connect workspace")

type exchangeTransport struct {
	origin string
	base   *http.Transport
}

func newPairingClient(server string, transport func(string) http.RoundTripper) workspacev1connect.WorkspacePairingServiceClient {
	hc := exchangeClient(server, transport)
	return workspacev1connect.NewWorkspacePairingServiceClient(
		connectrpc.NewClient(connecthttp.NewTransport(hc, server, connecthttp.WithReadMaxBytes(maxPairingResponseBytes))),
	)
}

// Start with the daemon's TLS policy. Redemption is single-use; never
// replay it via redirects, connection reuse or HTTP/2 stream retries.
func exchangeClient(origin string, transport func(string) http.RoundTripper) *http.Client {
	base, _ := transport(origin).(*http.Transport)
	if base != nil {
		base = base.Clone()
		base.Proxy = nil
		base.Protocols = new(http.Protocols)
		base.Protocols.SetHTTP1(true)
		base.ForceAttemptHTTP2 = false
		base.DisableKeepAlives = true
		if strings.HasPrefix(origin, "http://") && service.LocalOrigin(origin) {
			// Check the resolved IP even when the configured name is localhost.
			dialer := &net.Dialer{Timeout: requestTimeout, Control: loopbackOnly}
			base.DialContext = dialer.DialContext
		}
	}
	return &http.Client{
		Transport: exchangeTransport{origin: origin, base: base}, Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (t exchangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil || req.URL.User != nil || req.URL.Scheme+"://"+req.URL.Host != t.origin || req.Method != http.MethodPost {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("pairing: exchange requires a POST to its configured origin")
	}
	return t.base.RoundTrip(req)
}

func loopbackOnly(_, address string, _ syscall.RawConn) error {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().Unmap().IsLoopback() {
		return errors.New("local enrollment requires a loopback address")
	}
	return nil
}

func formatPairingRPCError(op string, err error) error {
	if ce, ok := errors.AsType[*connectrpc.Error](err); ok {
		if ce.Code() == connectrpc.CodeUnauthenticated || ce.Code() == connectrpc.CodeInvalidArgument {
			return &clikit.ExitError{Code: clikit.ConnectExitCode(ce.Code()), Err: errEnrollmentRefused}
		}
		return &clikit.ExitError{
			Code: clikit.ConnectExitCode(ce.Code()),
			Err:  fmt.Errorf("%s failed (%s)", op, ce.Code()),
		}
	}
	return &clikit.ExitError{
		Code: clikit.ExitCode(err),
		Err:  fmt.Errorf("%s failed", op),
	}
}
