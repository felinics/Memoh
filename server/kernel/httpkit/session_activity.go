package httpkit

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
)

const (
	cacheControlPublicToken = "public"
	wideFieldSessionRenewed = "session_renewed"
)

// SessionActivityOutcome reports optional refreshed session cookies and renewal state
// produced by a post-authorization SessionActivityFunc call.
type SessionActivityOutcome struct {
	// Cookies lists hardened session cookies to write onto the response before headers are committed.
	Cookies []*http.Cookie
	// Renewed reports whether the backing session expiry was extended during this request.
	Renewed bool
}

// SessionActivityFunc executes deferred post-authorization session activity tracking.
type SessionActivityFunc func(ctx context.Context) (SessionActivityOutcome, error)

type (
	sessionActivityKey   struct{}
	sessionActivityState struct {
		mu       sync.Mutex
		activity SessionActivityFunc
		resp     *statusRecorder
		logger   *slog.Logger
	}
)

// ArmSessionActivity pops the request's pending SessionActivityFunc off ctx and arms it on the
// edge response writer so credential material cannot linger into downstream handlers while execution
// is deferred until final response status and Cache-Control headers are verified before headers commit.
func ArmSessionActivity(ctx context.Context) {
	if ctx == nil {
		return
	}
	st, ok := ctx.Value(sessionActivityKey{}).(*sessionActivityState)
	if !ok || st == nil {
		return
	}
	fn := st.takeActivity()
	if fn == nil || st.resp == nil {
		return
	}
	st.resp.armSessionActivity(ctx, fn, st.logger)
}

// DiscardSessionActivity drops any pending or armed SessionActivityFunc associated with ctx
// without running it. Routes and interceptors call this on skipped, denied, failed, or panicked
// paths so deferred activity callbacks never execute or linger.
func DiscardSessionActivity(ctx context.Context) {
	if ctx == nil {
		return
	}
	st, ok := ctx.Value(sessionActivityKey{}).(*sessionActivityState)
	if !ok || st == nil {
		return
	}
	st.discard()
}

func clearEdgeSessionActivity(ctx context.Context, rec *statusRecorder) {
	DiscardSessionActivity(ctx)
	if rec != nil {
		rec.clearArmedSessionActivity()
	}
}

func withSessionActivity(
	ctx context.Context,
	activity SessionActivityFunc,
	resp *statusRecorder,
	logger *slog.Logger,
) context.Context {
	if activity == nil {
		return ctx
	}
	return context.WithValue(ctx, sessionActivityKey{}, &sessionActivityState{
		activity: activity,
		resp:     resp,
		logger:   logger,
	})
}

func (s *sessionActivityState) takeActivity() SessionActivityFunc {
	s.mu.Lock()
	fn := s.activity
	s.activity = nil
	s.mu.Unlock()
	return fn
}

func (s *sessionActivityState) discard() {
	s.takeActivity()
	if s.resp != nil {
		s.resp.clearArmedSessionActivity()
	}
}

func isPassiveSessionActivity(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, raw := range r.Header.Values(HeaderSessionActivity) {
		for token := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(token), SessionActivityPassive) {
				return true
			}
		}
	}
	return false
}

func shouldFlushSessionCookies(code int) bool {
	return code >= http.StatusOK &&
		code < http.StatusInternalServerError &&
		code != http.StatusUnauthorized &&
		code != http.StatusForbidden
}

func writeNonCollidingSessionCookies(w http.ResponseWriter, h http.Header, cookies []*http.Cookie) {
	if len(cookies) == 0 {
		return
	}
	existing := existingSetCookieNames(h)
	wroteAny := false
	for _, ck := range cookies {
		if ck == nil || strings.TrimSpace(ck.Name) == "" {
			continue
		}
		if existing != nil {
			if _, dup := existing[ck.Name]; dup {
				continue
			}
		} else {
			existing = make(map[string]struct{}, len(cookies))
		}
		http.SetCookie(w, ck)
		existing[ck.Name] = struct{}{}
		wroteAny = true
	}
	if wroteAny {
		ensureCacheControlNoStore(h)
	}
}

func hasCacheControlToken(values []string, target string) bool {
	for _, raw := range values {
		for directive := range strings.SplitSeq(raw, ",") {
			name, _, _ := strings.Cut(directive, "=")
			if strings.EqualFold(strings.TrimSpace(name), target) {
				return true
			}
		}
	}
	return false
}

func ensureCacheControlNoStore(h http.Header) {
	values := h.Values(HeaderCacheControl)
	if hasCacheControlToken(values, CacheControlNoStore) {
		return
	}
	for i := len(values) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(values[i]); trimmed != "" {
			updated := append([]string(nil), values...)
			updated[i] = trimmed + ", " + CacheControlNoStore
			h[HeaderCacheControl] = updated
			return
		}
	}
	h.Set(HeaderCacheControl, CacheControlNoStore)
}

func existingSetCookieNames(h http.Header) map[string]struct{} {
	values := h.Values(HeaderSetCookie)
	if len(values) == 0 {
		return nil
	}
	names := make(map[string]struct{}, len(values))
	for _, raw := range values {
		nv, _, _ := strings.Cut(raw, ";")
		name, _, ok := strings.Cut(nv, "=")
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names[trimmed] = struct{}{}
		}
	}
	return names
}
