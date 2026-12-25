package rpckit

import (
	"context"
	"net/http"
	"strings"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const upgradeTokenWebSocket = "websocket"

// authorizeWebSocketUpgrade enforces declared procedure authorization rules (plane, scope,
// machine-credential allowance, and required permission) before connecthttp upgrades the
// HTTP connection to WebSocket. Over WebSocket the Connect auth interceptor runs only after
// HTTP 101 and the first message arrive, so validating here prevents unauthenticated or
// unauthorized callers from establishing upgraded connections.
func (r *ServiceRegistrar) authorizeWebSocketUpgrade(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isWebSocketUpgrade(req) {
			if err := r.authorizeEdgeUpgrade(req.Context(), req.URL.Path); err != nil {
				httpkit.DiscardSessionActivity(req.Context())
				httpkit.WriteConnectError(req.Context(), w, req, err, 0)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

// authorizeEdgeUpgrade validates customer-plane and staff-plane procedure rules against the
// edge-authenticated AuthContext in ctx. Internal-plane callers authenticate inside the RPC
// interceptor instead, and unknown procedures fall through to return 404.
func (r *ServiceRegistrar) authorizeEdgeUpgrade(ctx context.Context, procedure string) error {
	rule, ok := r.RuleForProcedure(procedure)
	if !ok {
		return nil
	}
	switch rule.Plane {
	case commonv1.Plane_PLANE_CUSTOMER:
		return authorizeCustomerAccess(ctx, rule)
	case commonv1.Plane_PLANE_STAFF:
		return authorizeStaffAccess(ctx, rule)
	case commonv1.Plane_PLANE_INTERNAL:
		return nil
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return apperr.New(apperr.KindPermissionDenied, codeUnannotatedProcedure, "procedure missing authorization policy")
	default:
		return apperr.New(apperr.KindPermissionDenied, codeUnsupportedPlane, "unsupported authorization plane")
	}
}

// isWebSocketUpgrade reports whether any Upgrade header token names WebSocket. It matches at least every
// request that connecthttp would upgrade.
func isWebSocketUpgrade(req *http.Request) bool {
	for _, value := range req.Header.Values(httpkit.HeaderUpgrade) {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), upgradeTokenWebSocket) {
				return true
			}
		}
	}
	return false
}
