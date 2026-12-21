package transport

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	portalurl "github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

const (
	wellKnownWebAuthnPath         = "/.well-known/webauthn"
	wellKnownPasskeyEndpointsPath = "/.well-known/passkey-endpoints" // #nosec G101 -- Public well-known HTTP route path, not a credential.
	wellKnownChangePasswordPath   = "/.well-known/change-password"   // #nosec G101 -- Public well-known HTTP route path, not a credential.
	wellKnownWebAuthnCacheControl = "public, max-age=300"
	wellKnownPasskeyCacheControl  = "public, max-age=3600" // #nosec G101 -- Public HTTP Cache-Control header value, not a credential.
	wellKnownWebAuthnOpID         = "iam-wellknown-webauthn"
	wellKnownPasskeyEndpointsOpID = "iam-wellknown-passkey-endpoints"
	wellKnownChangePasswordOpID   = "iam-wellknown-change-password"
)

func (h *Handlers) registerWellKnownRoutes(router *httpkit.Router) {
	if router == nil {
		return
	}
	frontendBase := strings.TrimRight(strings.TrimSpace(h.options.FrontendBaseURL), "/")

	if h.options.WebAuthnEnabled && len(h.options.WebAuthnRelatedOrigins) > 0 {
		body, err := json.Marshal(struct {
			Origins []string `json:"origins"`
		}{
			Origins: slices.Clone(h.options.WebAuthnRelatedOrigins),
		})
		if err == nil {
			router.RegisterRawHTTP(httpkit.RawRouteSpec{
				OperationID: wellKnownWebAuthnOpID,
				Method:      http.MethodGet,
				Path:        wellKnownWebAuthnPath,
			}, authctx.Public, func(w http.ResponseWriter, _ *http.Request) {
				writeStaticWellKnownJSON(w, wellKnownWebAuthnCacheControl, body)
			})
		}
	}

	if h.options.WebAuthnEnabled {
		passkeysURL := frontendBase + portalurl.AccountSecurityPasskeys()
		body, err := json.Marshal(struct {
			Enroll string `json:"enroll"`
			Manage string `json:"manage"`
		}{
			Enroll: passkeysURL,
			Manage: passkeysURL,
		})
		if err == nil {
			router.RegisterRawHTTP(httpkit.RawRouteSpec{
				OperationID: wellKnownPasskeyEndpointsOpID,
				Method:      http.MethodGet,
				Path:        wellKnownPasskeyEndpointsPath,
			}, authctx.Public, func(w http.ResponseWriter, _ *http.Request) {
				writeStaticWellKnownJSON(w, wellKnownPasskeyCacheControl, body)
			})
		}
	}

	if h.options.LocalPasswordEnabled {
		passwordURL := frontendBase + portalurl.AccountSecurityPassword()
		router.RegisterRedirect(httpkit.RedirectSpec{
			OperationID:            wellKnownChangePasswordOpID,
			Method:                 http.MethodGet,
			Path:                   wellKnownChangePasswordPath,
			AllowedRedirectOrigins: redirectOrigins(frontendBase),
		}, authctx.Public, func(_ context.Context, _ *http.Request) (httpkit.RedirectResult, error) {
			return httpkit.RedirectResult{
				Location: passwordURL,
				Status:   http.StatusFound,
			}, nil
		})
	}
}

func writeStaticWellKnownJSON(w http.ResponseWriter, cacheControl string, body []byte) {
	w.Header().Set(httpkit.HeaderContentType, httpkit.MediaTypeJSON)
	w.Header().Set(httpkit.HeaderCacheControl, cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
