package httpkit

import (
	"context"
	"net/http"
	"strings"
)

type explicitBearerKey struct{}

// ExplicitBearer extracts a single Authorization: Bearer token when present.
// An explicit Bearer header blocks cookie fallback even when empty or malformed.
func ExplicitBearer(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	values := r.Header.Values(HeaderAuthorization)
	if len(values) > 1 {
		return "", true
	}
	if len(values) == 1 {
		words := strings.Fields(values[0])
		if len(words) != 0 && strings.EqualFold(words[0], AuthSchemeBearer) {
			if len(words) == 2 {
				return words[1], true
			}
			return "", true
		}
	}
	return "", false
}

// WithExplicitBearer records bearer header presence in request context before EdgeMiddleware scrubs the raw header.
func WithExplicitBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := ExplicitBearer(r); present {
			r = r.WithContext(context.WithValue(r.Context(), explicitBearerKey{}, true))
		}
		next.ServeHTTP(w, r)
	})
}

// HasExplicitBearer reports whether WithExplicitBearer observed an Authorization: Bearer header on the request.
func HasExplicitBearer(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	present, _ := ctx.Value(explicitBearerKey{}).(bool)
	return present
}
