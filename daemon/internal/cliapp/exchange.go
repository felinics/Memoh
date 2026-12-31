package cliapp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	maxPairingResponseBytes = 64 << 10
	http11ALPNProto         = "http/1.1"

	pairingStageRedeemRequest   = "redeem_request"
	pairingStageRedeemRPC       = "redeem_rpc"
	pairingStageRedeemTransport = "redeem_transport"
	pairingStageRedeemResponse  = "redeem_response"

	pairingCategoryTimeout = "timeout"

	pairingOutcomeRejected = "rejected"
	pairingOutcomeUnknown  = "unknown"
)

var (
	errEnrollmentRefused = errors.New("the setup code was rejected. Generate a new code in Settings > Workspaces > Connect workspace")
	errClientUpgradeReq  = errors.New("this client version is no longer supported for workspace enrollment; download and run the official installer for your platform")
	errExchangeOrigin    = errors.New("pairing: exchange requires a POST to its configured origin")
)

type pairingFailure struct {
	stage    string
	category string
	outcome  string
}

type pairingExchangeError struct {
	code    int
	failure pairingFailure
	err     error
}

type exchangeTransport struct {
	origin string
	base   *http.Transport
}

func (f pairingFailure) tag() string {
	if f.stage == "" || f.category == "" || f.outcome == "" {
		return ""
	}
	return fmt.Sprintf("[stage=%s category=%s outcome=%s]", f.stage, f.category, f.outcome)
}

func (e *pairingExchangeError) Error() string {
	if e.err == nil {
		return "connect workspace failed " + e.failure.tag()
	}
	if tag := e.failure.tag(); tag != "" {
		return e.err.Error() + " " + tag
	}
	return e.err.Error()
}

func (e *pairingExchangeError) Unwrap() error {
	return e.err
}

func (e *pairingExchangeError) ExitCode() int {
	return e.code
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
		if base.TLSClientConfig == nil {
			base.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			base.TLSClientConfig = base.TLSClientConfig.Clone()
		}
		base.TLSClientConfig.NextProtos = []string{http11ALPNProto}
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
		return nil, errExchangeOrigin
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

func isTLSError(err error) bool {
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.AlertError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	return false
}

func classifyConnectCode(code connectrpc.Code) pairingFailure {
	switch code {
	case connectrpc.CodeUnauthenticated, connectrpc.CodeInvalidArgument:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "rejected", outcome: pairingOutcomeRejected}
	case connectrpc.CodePermissionDenied:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "permission_denied", outcome: pairingOutcomeRejected}
	case connectrpc.CodeFailedPrecondition:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "failed_precondition", outcome: pairingOutcomeRejected}
	case connectrpc.CodeResourceExhausted:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "resource_exhausted", outcome: pairingOutcomeRejected}
	case connectrpc.CodeNotFound:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "not_found", outcome: pairingOutcomeRejected}
	case connectrpc.CodeUnimplemented:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "unimplemented", outcome: pairingOutcomeRejected}
	case connectrpc.CodeUnavailable:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "unavailable", outcome: pairingOutcomeUnknown}
	case connectrpc.CodeDeadlineExceeded:
		return pairingFailure{stage: pairingStageRedeemRPC, category: pairingCategoryTimeout, outcome: pairingOutcomeUnknown}
	case connectrpc.CodeCanceled:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "canceled", outcome: pairingOutcomeUnknown}
	case connectrpc.CodeInternal:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "internal", outcome: pairingOutcomeUnknown}
	default:
		return pairingFailure{stage: pairingStageRedeemRPC, category: "rpc_error", outcome: pairingOutcomeUnknown}
	}
}

func classifyTransportError(err error) pairingFailure {
	switch {
	case errors.Is(err, errExchangeOrigin):
		return pairingFailure{stage: pairingStageRedeemRequest, category: "origin_mismatch", outcome: pairingOutcomeUnknown}
	case errors.Is(err, http.ErrUseLastResponse):
		return pairingFailure{stage: pairingStageRedeemTransport, category: "redirect", outcome: pairingOutcomeUnknown}
	case errors.Is(err, context.DeadlineExceeded):
		return pairingFailure{stage: pairingStageRedeemTransport, category: pairingCategoryTimeout, outcome: pairingOutcomeUnknown}
	case errors.Is(err, context.Canceled):
		return pairingFailure{stage: pairingStageRedeemTransport, category: "canceled", outcome: pairingOutcomeUnknown}
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return pairingFailure{stage: pairingStageRedeemTransport, category: "dns", outcome: pairingOutcomeUnknown}
	}
	if isTLSError(err) {
		return pairingFailure{stage: pairingStageRedeemTransport, category: "tls", outcome: pairingOutcomeUnknown}
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return pairingFailure{stage: pairingStageRedeemTransport, category: pairingCategoryTimeout, outcome: pairingOutcomeUnknown}
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "dial" {
		return pairingFailure{stage: pairingStageRedeemTransport, category: "connect", outcome: pairingOutcomeUnknown}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return pairingFailure{stage: pairingStageRedeemTransport, category: "eof", outcome: pairingOutcomeUnknown}
	}
	return pairingFailure{stage: pairingStageRedeemTransport, category: "transport_error", outcome: pairingOutcomeUnknown}
}

func classifyPairingRPCError(err error) pairingFailure {
	if ce, ok := errors.AsType[*connectrpc.Error](err); ok {
		return classifyConnectCode(ce.Code())
	}
	return classifyTransportError(err)
}

func pairingResponseError(err error) error {
	return &pairingExchangeError{
		code:    clikit.ExitUnavailable,
		failure: pairingFailure{stage: pairingStageRedeemResponse, category: "invalid_response", outcome: pairingOutcomeUnknown},
		err:     err,
	}
}

func formatPairingRPCError(op string, err error) error {
	failure := classifyPairingRPCError(err)
	if ce, ok := errors.AsType[*connectrpc.Error](err); ok {
		if hasPairingErrorCode(ce, wspub.CodeClientUpgradeRequired) {
			return &pairingExchangeError{
				code:    clikit.ExitUnavailable,
				failure: pairingFailure{stage: pairingStageRedeemRPC, category: "client_upgrade_required", outcome: pairingOutcomeRejected},
				err:     errClientUpgradeReq,
			}
		}
		if ce.Code() == connectrpc.CodeUnauthenticated || ce.Code() == connectrpc.CodeInvalidArgument {
			return &pairingExchangeError{
				code:    clikit.ConnectExitCode(ce.Code()),
				failure: failure,
				err:     errEnrollmentRefused,
			}
		}
		return &pairingExchangeError{
			code:    clikit.ConnectExitCode(ce.Code()),
			failure: failure,
			err:     fmt.Errorf("%s failed (%s)", op, ce.Code()),
		}
	}
	return &pairingExchangeError{
		code:    clikit.ExitCode(err),
		failure: failure,
		err:     fmt.Errorf("%s failed", op),
	}
}

func hasPairingErrorCode(ce *connectrpc.Error, code string) bool {
	for _, detail := range ce.Details() {
		val, err := connectproto.UnmarshalErrorDetail(detail)
		if err != nil {
			continue
		}
		if info, ok := val.(*commonv1.ErrorDetail); ok && info.GetCode() == code {
			return true
		}
	}
	return false
}
