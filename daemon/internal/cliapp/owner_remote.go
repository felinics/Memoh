package cliapp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	ownerRemoteTimeout       = 15 * time.Second
	maxOwnerRemoteReplyBytes = 128 << 10
)

var (
	_ ownerauth.RemoteClient = (*nativeSessionRemoteClient)(nil)

	errOwnerRemoteOrigin = errors.New("ownerauth remote: request must target configured origin")
)

type nativeSessionRemoteClient struct {
	transportFn func(string) http.RoundTripper
}

type ownerRemoteTransport struct {
	origin string
	bearer string
	base   http.RoundTripper
}

func newNativeSessionRemoteClient() ownerauth.RemoteClient {
	return &nativeSessionRemoteClient{transportFn: newTransport}
}

func (c *nativeSessionRemoteClient) StartNativeLogin(
	ctx context.Context,
	serverBaseURL, clientName, verifierChallengeSHA256 string,
) (ownerauth.StartLoginResult, error) {
	client, err := c.newClient(serverBaseURL, "")
	if err != nil {
		return ownerauth.StartLoginResult{}, err
	}
	resp, err := client.StartNativeLogin(ctx, &iamv1.StartNativeLoginRequest{
		ClientName:        clientName,
		VerifierChallenge: verifierChallengeSHA256,
	})
	if err != nil {
		return ownerauth.StartLoginResult{}, mapNativeSessionError(err)
	}
	return ownerauth.StartLoginResult{
		DeviceCode:              resp.GetDeviceCode(),
		UserCode:                resp.GetUserCode(),
		VerificationURI:         resp.GetVerificationUri(),
		VerificationURIComplete: resp.GetVerificationUriComplete(),
		IntervalSeconds:         int(resp.GetIntervalSeconds()),
		ExpiresIn:               time.Duration(resp.GetExpiresInSeconds()) * time.Second,
	}, nil
}

func (c *nativeSessionRemoteClient) PollNativeLogin(
	ctx context.Context,
	serverBaseURL, deviceCode, verifier string,
) (ownerauth.PollLoginResult, error) {
	client, err := c.newClient(serverBaseURL, "")
	if err != nil {
		return ownerauth.PollLoginResult{}, err
	}
	resp, err := client.PollNativeLogin(ctx, &iamv1.PollNativeLoginRequest{
		DeviceCode: deviceCode,
		Verifier:   verifier,
	})
	if err != nil {
		return ownerauth.PollLoginResult{}, mapNativeSessionError(err)
	}
	out := ownerauth.PollLoginResult{
		Status:     fromProtoNativePollStatus(resp.GetStatus()),
		GrantToken: resp.GetGrantToken(),
		SessionID:  resp.GetSessionId(),
		UserID:     resp.GetUserId(),
		TeamID:     resp.GetTenantId(),
	}
	if gen := resp.GetContextGeneration(); gen > 0 {
		out.ContextGeneration = uint64(gen)
	}
	if ts := resp.GetExpiresAt(); ts != nil {
		out.ExpiresAt = ts.AsTime().UTC()
	}
	return out, nil
}

func (c *nativeSessionRemoteClient) IssueNativeTicket(
	ctx context.Context,
	req ownerauth.IssueTicketParams,
) (ownerauth.IssuedTicket, error) {
	aud, err := toProtoNativeAudience(req.Audience)
	if err != nil {
		return ownerauth.IssuedTicket{}, err
	}
	client, err := c.newClient(req.ServerBaseURL, req.GrantToken)
	if err != nil {
		return ownerauth.IssuedTicket{}, err
	}
	rpcReq := &iamv1.IssueNativeTicketRequest{
		Audience:                  aud,
		ExpectedContextGeneration: clampUint64ToInt64(req.ExpectedContextGeneration),
		TenantId:                  strings.TrimSpace(req.TeamID),
		WorkspaceCredentialId:     strings.TrimSpace(req.WorkspaceCredentialID),
	}
	resp, err := client.IssueNativeTicket(ctx, rpcReq)
	if err != nil {
		return ownerauth.IssuedTicket{}, mapNativeSessionError(err)
	}
	out := ownerauth.IssuedTicket{
		AccessToken: resp.GetAccessToken(),
		TicketID:    resp.GetTicketId(),
		TeamID:      resp.GetTenantId(),
	}
	if gen := resp.GetContextGeneration(); gen > 0 {
		out.ContextGeneration = uint64(gen)
	}
	if ts := resp.GetExpiresAt(); ts != nil {
		out.ExpiresAt = ts.AsTime().UTC()
	}
	return out, nil
}

func (c *nativeSessionRemoteClient) SwitchNativeTeam(
	ctx context.Context,
	req ownerauth.SwitchTeamParams,
) (ownerauth.SwitchedTeam, error) {
	client, err := c.newClient(req.ServerBaseURL, req.GrantToken)
	if err != nil {
		return ownerauth.SwitchedTeam{}, err
	}
	resp, err := client.SwitchNativeTeam(ctx, &iamv1.SwitchNativeTeamRequest{
		TargetTenantId:            strings.TrimSpace(req.TargetTeamID),
		ExpectedContextGeneration: clampUint64ToInt64(req.ExpectedContextGeneration),
	})
	if err != nil {
		return ownerauth.SwitchedTeam{}, mapNativeSessionError(err)
	}
	out := ownerauth.SwitchedTeam{TeamID: resp.GetTenantId()}
	if gen := resp.GetContextGeneration(); gen > 0 {
		out.ContextGeneration = uint64(gen)
	}
	return out, nil
}

func (c *nativeSessionRemoteClient) RevokeNativeSession(
	ctx context.Context,
	serverBaseURL, grantToken, sessionID string,
) error {
	client, err := c.newClient(serverBaseURL, grantToken)
	if err != nil {
		return err
	}
	_, err = client.RevokeNativeSession(ctx, &iamv1.RevokeNativeSessionRequest{
		SessionId: strings.TrimSpace(sessionID),
	})
	if err != nil {
		return mapNativeSessionError(err)
	}
	return nil
}

func (c *nativeSessionRemoteClient) newClient(serverBaseURL, bearer string) (iamv1connect.NativeSessionServiceClient, error) {
	origin, baseURL, err := validateOwnerRemoteOrigin(serverBaseURL)
	if err != nil {
		return nil, err
	}
	transportFn := c.transportFn
	if transportFn == nil {
		transportFn = newTransport
	}
	httpClient := newOwnerRemoteHTTPClient(origin, bearer, transportFn)
	rpcClient := connectrpc.NewClient(
		connecthttp.NewTransport(httpClient, baseURL, connecthttp.WithReadMaxBytes(maxOwnerRemoteReplyBytes)),
	)
	return iamv1connect.NewNativeSessionServiceClient(rpcClient), nil
}

// newOwnerRemoteHTTPClient isolates owner-auth writes onto fresh HTTP/1.1 connections
// with redirects disabled and keep-alives turned off so single-use PKCE redemptions,
// team switches, and revocations are never silently replayed on pooled sockets.
func newOwnerRemoteHTTPClient(origin, bearer string, transportFn func(string) http.RoundTripper) *http.Client {
	base := hardenOwnerRemoteTransport(origin, transportFn(origin))
	return &http.Client{
		Timeout: ownerRemoteTimeout,
		Transport: ownerRemoteTransport{
			origin: origin,
			bearer: bearer,
			base:   base,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func hardenOwnerRemoteTransport(origin string, base http.RoundTripper) http.RoundTripper {
	tr, ok := base.(*http.Transport)
	if !ok || tr == nil {
		return base
	}
	cloned := tr.Clone()
	cloned.Protocols = new(http.Protocols)
	cloned.Protocols.SetHTTP1(true)
	cloned.ForceAttemptHTTP2 = false
	cloned.DisableKeepAlives = true
	cloned.TLSClientConfig = cloneOwnerRemoteTLSConfig(cloned.TLSClientConfig)
	if strings.HasPrefix(origin, "http://") {
		cloned.Proxy = nil
		if service.LocalOrigin(origin) {
			dialer := &net.Dialer{Timeout: ownerRemoteTimeout, Control: loopbackOnly}
			cloned.DialContext = dialer.DialContext
		}
	}
	return cloned
}

func cloneOwnerRemoteTLSConfig(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{http11ALPNProto}}
	}
	cloned := cfg.Clone()
	cloned.NextProtos = []string{http11ALPNProto}
	return cloned
}

func (t ownerRemoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil || req.URL.User != nil || req.Method != http.MethodPost {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errOwnerRemoteOrigin
	}
	reqOrigin := strings.ToLower(req.URL.Scheme) + "://" + strings.ToLower(req.URL.Host)
	if reqOrigin != t.origin {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errOwnerRemoteOrigin
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Cache-Control", "no-store")
	if t.bearer != "" {
		clone.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	return t.base.RoundTrip(clone)
}

func validateOwnerRemoteOrigin(raw string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", errOwnerRemoteOrigin
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && (scheme != "http" || !service.LocalOrigin(trimmed)) {
		return "", "", errOwnerRemoteOrigin
	}
	parsed.Scheme = scheme
	parsed.Host = strings.ToLower(parsed.Host)
	origin := parsed.Scheme + "://" + parsed.Host
	return origin, parsed.String(), nil
}

func toProtoNativeAudience(aud ownerauth.TicketAudience) (iamv1.NativeTicketAudience, error) {
	switch aud {
	case ownerauth.TicketAudienceAPI:
		return iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API, nil
	case ownerauth.TicketAudienceConnector:
		return iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_CONNECTOR, nil
	case ownerauth.TicketAudienceLink:
		return iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK, nil
	default:
		return iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_UNSPECIFIED, fmt.Errorf("ownerauth remote: unsupported ticket audience %q", aud)
	}
}

func fromProtoNativePollStatus(status iamv1.NativeLoginPollStatus) ownerauth.PollStatus {
	switch status {
	case iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_PENDING:
		return ownerauth.PollStatusPending
	case iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_SLOW_DOWN:
		return ownerauth.PollStatusSlowDown
	case iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_DENIED:
		return ownerauth.PollStatusDenied
	case iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_EXPIRED:
		return ownerauth.PollStatusExpired
	case iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED:
		return ownerauth.PollStatusApproved
	default:
		return ""
	}
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func mapNativeSessionError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	connectErr, ok := errors.AsType[*connectrpc.Error](err)
	if !ok {
		return err
	}
	if mapped := mapNativeSessionErrorDetail(connectErr, err); mapped != nil {
		return mapped
	}
	switch connectErr.Code() {
	case connectrpc.CodeUnauthenticated:
		return fmt.Errorf("%w: %w", ownerauth.ErrRemoteSessionRevoked, err)
	case connectrpc.CodePermissionDenied:
		return fmt.Errorf("%w: %w", ownerauth.ErrRemoteTeamForbidden, err)
	case connectrpc.CodeAborted, connectrpc.CodeAlreadyExists:
		return fmt.Errorf("%w: %w", ownerauth.ErrRemoteRevisionConflict, err)
	default:
		return err
	}
}

func mapNativeSessionErrorDetail(connectErr *connectrpc.Error, rawErr error) error {
	for _, detail := range connectErr.Details() {
		value, unmarshalErr := connectproto.UnmarshalErrorDetail(detail)
		if unmarshalErr != nil {
			continue
		}
		info, isDetail := value.(*commonv1.ErrorDetail)
		if !isDetail {
			continue
		}
		switch info.GetCode() {
		case iampub.CodeNativeSessionExpired:
			return fmt.Errorf("%w: %w", ownerauth.ErrRemoteSessionExpired, rawErr)
		case iampub.CodeNativeSessionRevoked, iampub.CodeSessionNotFound, iampub.CodeUserInactive, "auth.invalid_token":
			return fmt.Errorf("%w: %w", ownerauth.ErrRemoteSessionRevoked, rawErr)
		case iampub.CodeNativeLinkCredentialInvalid, iampub.CodeNativeLinkNotBound:
			return fmt.Errorf("%w: %w", ownerauth.ErrRemoteLinkCredentialInvalid, rawErr)
		case wspub.CodeWorkspaceDisabled:
			// Temporarily disabled workspace must never clear local LinkBinding or root grant.
			return rawErr
		case iampub.CodeTenantForbidden, iampub.CodeTenantNotFound, iampub.CodeMemberNotFound, "auth.forbidden":
			return fmt.Errorf("%w: %w", ownerauth.ErrRemoteTeamForbidden, rawErr)
		case iampub.CodeNativeContextGenerationMismatch:
			return fmt.Errorf("%w: %w", ownerauth.ErrRemoteRevisionConflict, rawErr)
		}
	}
	return nil
}
