// Package rpcclient implements process-agnostic ConnectRPC client adapters for
// the IAM internal (:19090) AuthzService read-only lifecycle snapshot ports.
package rpcclient

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var _ public.LifecycleReader = (*Client)(nil)

// Client adapts memoh.iam.authz.v1.AuthzService over ConnectRPC to IAM public read contracts.
type Client struct {
	authz iamauthzv1connect.AuthzServiceClient
}

// New constructs a validated internal ConnectRPC Client dialing the target IAM :19090 endpoint.
func New(cfg rpckit.ClientConfig, opts ...connecthttp.Option) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	conn := rpckit.NewClientWithInterceptors(
		rpckit.NewHTTPClient(cfg),
		cfg.BaseURL,
		[]connect.ClientInterceptor{rpckit.NewClientInterceptor(cfg)},
		opts...,
	)
	return NewFromClient(conn), nil
}

// NewFromClient wraps an existing configured ConnectRPC *connect.Client targeting IAM :19090.
func NewFromClient(conn *connect.Client) *Client {
	return &Client{
		authz: iamauthzv1connect.NewAuthzServiceClient(conn),
	}
}

// GetTeamLifecycleState fetches the authoritative team lifecycle snapshot over internal ConnectRPC.
func (c *Client) GetTeamLifecycleState(ctx context.Context, teamID public.TeamID) (public.TeamLifecycleState, error) {
	if c == nil || c.authz == nil {
		return public.TeamLifecycleState{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "iam rpcclient is not initialized")
	}
	if teamID.IsZero() {
		return public.TeamLifecycleState{}, apperr.FieldError(public.CodeInvalidInput, "team_id is required", "team_id", apperr.ViolationRequired, "team_id is required")
	}
	resp, err := c.authz.GetTeamLifecycleState(ctx, &iamauthzv1.GetTeamLifecycleStateRequest{
		TeamId: teamID.String(),
	})
	if err != nil {
		return public.TeamLifecycleState{}, fmt.Errorf("iam rpcclient GetTeamLifecycleState: %w", err)
	}
	resolvedTeamID := teamID
	if resp.GetTeamId() != "" {
		parsed, parseErr := public.ParseTeamUUID(resp.GetTeamId())
		if parseErr != nil {
			return public.TeamLifecycleState{}, fmt.Errorf("iam rpcclient GetTeamLifecycleState invalid team_id: %w", parseErr)
		}
		resolvedTeamID = public.TeamIDFromUUID(parsed)
	}
	return public.TeamLifecycleState{
		Found:       resp.GetFound(),
		TeamID:      resolvedTeamID,
		Status:      public.TeamStatus(resp.GetStatus()),
		Suspended:   resp.GetSuspended(),
		SuspendedAt: protoTimePtr(resp.GetSuspendedAt()),
		DeleteAfter: protoTimePtr(resp.GetDeleteAfter()),
		ResolvedAt:  protoTime(resp.GetResolvedAt()),
	}, nil
}

// GetUserLifecycleState fetches the authoritative user lifecycle snapshot over internal ConnectRPC.
func (c *Client) GetUserLifecycleState(ctx context.Context, userID public.UserID) (public.UserLifecycleState, error) {
	if c == nil || c.authz == nil {
		return public.UserLifecycleState{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "iam rpcclient is not initialized")
	}
	if userID.IsZero() {
		return public.UserLifecycleState{}, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	resp, err := c.authz.GetUserLifecycleState(ctx, &iamauthzv1.GetUserLifecycleStateRequest{
		UserId: userID.String(),
	})
	if err != nil {
		return public.UserLifecycleState{}, fmt.Errorf("iam rpcclient GetUserLifecycleState: %w", err)
	}
	resolvedUserID := userID
	if resp.GetUserId() != "" {
		parsed, parseErr := public.ParseUserUUID(resp.GetUserId())
		if parseErr != nil {
			return public.UserLifecycleState{}, fmt.Errorf("iam rpcclient GetUserLifecycleState invalid user_id: %w", parseErr)
		}
		resolvedUserID = public.UserIDFromUUID(parsed)
	}
	return public.UserLifecycleState{
		Found:       resp.GetFound(),
		UserID:      resolvedUserID,
		Status:      public.UserStatus(resp.GetStatus()),
		Suspended:   resp.GetSuspended(),
		SuspendedAt: protoTimePtr(resp.GetSuspendedAt()),
		ResolvedAt:  protoTime(resp.GetResolvedAt()),
	}, nil
}

func protoTimePtr(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime().UTC()
	return &t
}

func protoTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}
