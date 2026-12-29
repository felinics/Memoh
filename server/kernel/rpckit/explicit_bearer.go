package rpckit

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

// RequireValidExplicitBearer prevents explicitly rejected Bearers from becoming anonymous on Unary and Streaming RPCs.
// Requests with only a stale browser cookie may still use public login and admission routes.
func RequireValidExplicitBearer() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if httpkit.HasExplicitBearer(ctx) {
				if _, ok := authctx.FromContext(ctx); !ok {
					return ToConnectError(ctx, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential"))
				}
			}
			return next(ctx, spec, stream)
		}
	}
}
