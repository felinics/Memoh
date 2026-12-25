package rpckit

import (
	"net/http"
	"strings"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const upgradeTokenWebSocket = "websocket"

// refuseUnauthenticatedUpgrade answers a WebSocket handshake for a procedure that requires an authenticated
// customer or staff caller with unauthenticated (HTTP 401) while the request is still plain HTTP. Over
// WebSocket the auth interceptor runs only after the connection upgrades and the first message arrives, so
// without this check an anonymous client would hold an upgraded connection before being refused.
func (r *ServiceRegistrar) refuseUnauthenticatedUpgrade(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isWebSocketUpgrade(req) && r.requiresEdgePrincipal(req.URL.Path) {
			if _, ok := authctx.FromContext(req.Context()); !ok {
				err := apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "authentication required")
				httpkit.WriteConnectError(req.Context(), w, req, err, 0)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

// requiresEdgePrincipal reports whether procedure requires a customer or staff principal, which the HTTP edge
// authenticates before any handler runs. Internal-plane callers prove their identity inside the RPC instead.
func (r *ServiceRegistrar) requiresEdgePrincipal(procedure string) bool {
	rule, ok := r.RuleForProcedure(procedure)
	if !ok || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		return false
	}
	return rule.Plane == commonv1.Plane_PLANE_CUSTOMER || rule.Plane == commonv1.Plane_PLANE_STAFF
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
