package rpckit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestRequireValidExplicitBearer(t *testing.T) {
	t.Parallel()

	ic := rpckit.RequireValidExplicitBearer()
	called := 0
	wrapped := ic(func(context.Context, connect.Spec, connect.ServerStream) error {
		called++
		return nil
	})

	// 1. No explicit bearer -> allowed to proceed anonymously.
	if err := wrapped(t.Context(), connect.Spec{}, nil); err != nil || called != 1 {
		t.Fatalf("anonymous without explicit bearer = (%v, called=%d), want (nil, 1)", err, called)
	}

	// 2 & 3. Explicit bearer without resolved AuthContext -> rejected; with AuthContext -> allowed.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	req.Header.Set(httpkit.HeaderAuthorization, "Bearer invalid")
	httpkit.WithExplicitBearer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		err := wrapped(r.Context(), connect.Spec{}, nil)
		if connect.CodeOf(err) != connect.CodeUnauthenticated || called != 1 {
			t.Fatalf("unresolved explicit bearer = (%v, called=%d), want CodeUnauthenticated and called=1", err, called)
		}
		authedCtx := authctx.WithContext(r.Context(), authctx.AuthContext{
			Plane:   authctx.PlaneMachine,
			ActorID: uuid.NewV7(),
		})
		if err := wrapped(authedCtx, connect.Spec{}, nil); err != nil || called != 2 {
			t.Fatalf("resolved explicit bearer = (%v, called=%d), want (nil, 2)", err, called)
		}
	})).ServeHTTP(httptest.NewRecorder(), req)
}
