package httpkit

import (
	"net/http"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	headerCORSAllowOrigin      = "Access-Control-Allow-Origin"
	headerCORSAllowCredentials = "Access-Control-Allow-Credentials"
	headerCORSExposeHeaders    = "Access-Control-Expose-Headers"
	headerCORSRequestMethod    = "Access-Control-Request-Method"
	headerCORSAllowMethods     = "Access-Control-Allow-Methods"
	headerCORSAllowHeaders     = "Access-Control-Allow-Headers"
	headerCORSMaxAge           = "Access-Control-Max-Age"

	corsAllowCredentialsTrue = "true"
	corsMaxAgeSeconds        = "600"
	corsAllowedMethods       = "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"
	corsExposedHeaders       = "X-Request-Id, X-Trace-Id, Retry-After, Connect-Content-Encoding, Connect-Accept-Encoding"
)

func buildEdgeCSRFProtection(next http.Handler, origins []string) (*http.CrossOriginProtection, map[string]struct{}) {
	csrf := http.NewCrossOriginProtection()
	trustedOrigins := make(map[string]struct{}, len(origins))
	for _, origin := range origins {
		if err := csrf.AddTrustedOrigin(origin); err == nil {
			trustedOrigins[origin] = struct{}{}
		}
	}
	router, _ := next.(*Router)
	if router != nil {
		for _, pattern := range router.CrossSitePostPatterns() {
			csrf.AddInsecureBypassPattern(pattern)
		}
	}
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := apperr.New(apperr.KindPermissionDenied, CodeCSRFRejected, "cross-origin request rejected")
		if isConnectEdgeRequest(router, r) {
			WriteConnectError(r.Context(), w, r, err, http.StatusForbidden)
			return
		}
		WriteError(r.Context(), w, err)
	}))
	return csrf, trustedOrigins
}

func applyCORSAndHandlePreflight(
	w http.ResponseWriter,
	r *http.Request,
	cfg EdgeConfig,
	trustedOrigins map[string]struct{},
) bool {
	if len(trustedOrigins) == 0 {
		return false
	}
	w.Header().Add(HeaderVary, HeaderOrigin)
	reqOrigin := r.Header.Get(HeaderOrigin)
	if reqOrigin == "" {
		return false
	}
	if _, ok := trustedOrigins[reqOrigin]; !ok {
		return false
	}
	w.Header().Set(headerCORSAllowOrigin, reqOrigin)
	w.Header().Set(headerCORSAllowCredentials, corsAllowCredentialsTrue)
	w.Header().Set(headerCORSExposeHeaders, corsExposedHeaders)
	if r.Method == http.MethodOptions && r.Header.Get(headerCORSRequestMethod) != "" {
		w.Header().Set(headerCORSAllowMethods, corsAllowedMethods)
		w.Header().Set(
			headerCORSAllowHeaders,
			"Authorization, Content-Type, Accept-Language, "+cfg.tenantHeader()+", "+HeaderActOnBehalfOf+", "+HeaderCaptchaProvider+", "+HeaderCaptchaToken+", "+HeaderSessionActivity+", Connect-Protocol-Version, Connect-Timeout-Ms, Connect-Content-Encoding, Connect-Accept-Encoding",
		)
		w.Header().Set(headerCORSMaxAge, corsMaxAgeSeconds)
		return true
	}
	return false
}
