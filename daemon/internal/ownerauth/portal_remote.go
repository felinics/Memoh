package ownerauth

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

var (
	errPortalConsumed = errors.New("ownerauth: claim handle closed or already used")
	errClaimRejected  = errors.New("ownerauth: workspace claim rejected")
	errNotCompleted   = errors.New("ownerauth: enrollment not confirmed")
)

type portalTransport struct {
	base                     *http.Transport
	origin, bearer, tenantID string
}

// IsClaimRejected reports only pre-dispatch failures and explicit remote
// rejections. Lost replies, malformed success and write failures are ambiguous.
func IsClaimRejected(err error) bool {
	return errors.Is(err, errClaimRejected)
}

func claimFailure(err error) error {
	if remote, ok := errors.AsType[*connectrpc.Error](err); ok && remote.IsRemote() {
		switch remote.Code() {
		case connectrpc.CodeInvalidArgument, connectrpc.CodeUnauthenticated, connectrpc.CodePermissionDenied,
			connectrpc.CodeFailedPrecondition, connectrpc.CodeNotFound, connectrpc.CodeAborted,
			connectrpc.CodeResourceExhausted:
			return errors.Join(errClaimRejected, portalFailure(err))
		default:
			return portalFailure(err)
		}
	}
	return portalFailure(err)
}

// Never return an upstream message, detail or transport error that may
// contain reflected credentials.
func portalFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return fmt.Errorf("ownerauth: enrollment RPC failed (%s)", connectrpc.CodeOf(err))
}

func portalOrigin(raw string) (string, error) {
	origin, err := clikit.ParseWorkspaceOrigin(raw)
	if err != nil || (!strings.HasPrefix(origin, "https://") && !service.LocalOrigin(origin)) {
		return "", ErrLinkBindingMismatch
	}
	return origin, nil
}

func (t portalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.User != nil || req.URL.Scheme+"://"+req.URL.Host != t.origin {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrLinkBindingMismatch
	}
	out := req.Clone(req.Context())
	out.Header.Set("Cache-Control", "no-store")
	if t.bearer != "" {
		out.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	if t.tenantID != "" {
		out.Header.Set(httpkit.DefaultTenantHeader, t.tenantID)
	}
	return t.base.RoundTrip(out)
}

// Use a fresh HTTP/1.1 connection with no redirects, ambient cookies, proxy
// or pooled retries. A verifier must not be replayed by the transport.
func portalClient(origin, bearer, tenantID string) *connectrpc.Client {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	base := &http.Transport{
		DisableKeepAlives: true, Protocols: protocols,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13},
	}
	if strings.HasPrefix(origin, "http://") {
		dialer := &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
			addr, err := netip.ParseAddrPort(address)
			if err != nil || !addr.Addr().Unmap().IsLoopback() {
				return ErrLinkBindingMismatch
			}
			return nil
		}}
		base.DialContext = dialer.DialContext
	}
	client := &http.Client{
		Timeout:       15 * time.Second,
		Transport:     portalTransport{base: base, origin: origin, bearer: bearer, tenantID: tenantID},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return connectrpc.NewClient(connecthttp.NewTransport(client, origin, connecthttp.WithReadMaxBytes(128<<10)))
}

// CompleteEnrollment confirms the exact binding after its first heartbeat.
// Unlike Claim, this RPC is idempotent and may race route publication.
func CompleteEnrollment(ctx context.Context, serviceDir, serverURL, enrollmentID, workspaceID, credentialID string) error {
	server, err := portalOrigin(serverURL)
	if err != nil || !portalID(enrollmentID, "wen") || !portalID(workspaceID, "wks") || !portalID(credentialID, "wcr") {
		return ErrLinkBindingMismatch
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req := &iamv1.CompleteWorkspaceEnrollmentRequest{
		EnrollmentId: enrollmentID, WorkspaceId: workspaceID, CredentialId: credentialID,
	}
	for i := range 3 {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(i) * 150 * time.Millisecond):
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		attempt, stop := context.WithTimeout(ctx, 1800*time.Millisecond)
		err = completeOnce(attempt, serviceDir, server, req)
		stop()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var retry bool
		retry, err = completionFailure(err)
		if !retry {
			return err
		}
	}
	return err
}

func completionFailure(err error) (bool, error) {
	if _, ok := errors.AsType[*connectrpc.Error](err); !ok {
		return errors.Is(err, errNotCompleted) || errors.Is(err, context.DeadlineExceeded), err
	}
	switch connectrpc.CodeOf(err) {
	case connectrpc.CodeUnavailable, connectrpc.CodeDeadlineExceeded, connectrpc.CodeFailedPrecondition, connectrpc.CodeAborted:
		return true, portalFailure(err)
	default:
		return false, portalFailure(err)
	}
}

func completeOnce(ctx context.Context, serviceDir, server string, req *iamv1.CompleteWorkspaceEnrollmentRequest) error {
	root, dir, err := openOwnerRoot(serviceDir)
	if err != nil {
		return err
	}
	st, _, err := readPersistedState(root, dir)
	_ = root.Close()
	if err != nil {
		return err
	}
	b := st.LinkBinding
	if b == nil || b.WorkspaceID != req.GetWorkspaceId() || b.CredentialID != req.GetCredentialId() ||
		b.APIBase != server || !matchesPortalSession(st, server, b.LinkTenantID, b.ConnectorBase) {
		return ErrLinkBindingMismatch
	}
	client := iamv1connect.NewNativeSessionServiceClient(portalClient(server, st.Grant, ""))
	res, err := client.CompleteWorkspaceEnrollment(ctx, req)
	if err != nil {
		return err
	}
	if !res.GetCompleted() {
		return errNotCompleted
	}
	return nil
}
