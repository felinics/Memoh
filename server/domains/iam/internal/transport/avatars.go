package transport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	avatarRoutePattern           = public.AvatarRoutePrefix + "/{kind}/{id}/{file}"
	avatarServeOpID              = "iam-get-avatar"
	mediaTypeImagePNG            = "image/png"
	avatarCacheControlImmutable  = "public, max-age=31536000, immutable"
	avatarServingCSP             = "default-src 'none'; sandbox"
	headerCrossOriginResourcePol = "Cross-Origin-Resource-Policy"
	crossOriginResourcePolCross  = "cross-origin"
	headerContentLength          = "Content-Length"
	headerContentDisposition     = "Content-Disposition"
	contentDispositionInline     = "inline"
	headerETag                   = "ETag"
	headerIfNoneMatch            = "If-None-Match"
)

func (h *Handlers) registerAvatarRoutes(router *httpkit.Router) {
	if router == nil || strings.TrimSpace(h.options.AvatarPublicBaseURL) != "" {
		return
	}
	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:     avatarServeOpID,
		Method:          http.MethodGet,
		Path:            avatarRoutePattern,
		SkipCookieAuth:  true,
		PublicCacheable: true,
	}, authctx.Public, h.handleGetAvatar)
}

func (h *Handlers) handleGetAvatar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	file, key, ok := h.resolveAvatarRequestPath(r)
	if !ok {
		writeAvatarError(ctx, w, avatarNotFoundError())
		return
	}

	etag := fmt.Sprintf("%q", file)
	matchedETag := ifNoneMatchMatches(r.Header.Values(headerIfNoneMatch), etag)

	if r.Method == http.MethodHead || matchedETag {
		h.handleHeadAvatar(w, r, etag, key, matchedETag)
		return
	}

	body, contentLength, err := h.avatars.Open(ctx, key)
	if err != nil {
		writeAvatarError(ctx, w, err)
		return
	}
	defer func() { _ = body.Close() }()

	if contentLength > public.AvatarMaxBytes {
		writeAvatarError(ctx, w, avatarUnavailableError())
		return
	}

	// Buffer the sanitized avatar (typically 15-120 KiB, hard-capped at 2 MiB) before sending 200 OK
	// so truncated chunked responses, zero-byte blobs, or mid-stream read errors never poison 1-year immutable caches.
	data, readErr := io.ReadAll(io.LimitReader(body, public.AvatarMaxBytes+1))
	if readErr != nil || len(data) == 0 || len(data) > public.AvatarMaxBytes {
		writeAvatarError(ctx, w, avatarUnavailableError())
		return
	}

	writeAvatarResponseHeaders(w, etag, int64(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handlers) resolveAvatarRequestPath(r *http.Request) (string, string, bool) {
	if h.avatars == nil || strings.TrimSpace(h.options.AvatarPublicBaseURL) != "" {
		return "", "", false
	}
	if rawPath := r.URL.RawPath; rawPath != "" {
		lowerRaw := strings.ToLower(rawPath)
		if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%5c") || strings.Contains(rawPath, "..") {
			return "", "", false
		}
	}
	file := r.PathValue("file")
	key, err := h.avatars.ValidatePath(r.PathValue("kind"), r.PathValue("id"), file)
	if err != nil || r.URL.Path != public.AvatarRoutePrefix+"/"+key {
		return "", "", false
	}
	return file, key, true
}

func (h *Handlers) handleHeadAvatar(w http.ResponseWriter, r *http.Request, etag, key string, matchedETag bool) {
	ctx := r.Context()
	contentLength, headErr := h.avatars.Head(ctx, key)
	if headErr != nil {
		writeAvatarError(ctx, w, headErr)
		return
	}
	if contentLength <= 0 || contentLength > public.AvatarMaxBytes {
		writeAvatarError(ctx, w, avatarUnavailableError())
		return
	}
	if matchedETag {
		writeAvatarNotModifiedHeaders(w, etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeAvatarResponseHeaders(w, etag, contentLength)
	w.WriteHeader(http.StatusOK)
}

func writeAvatarNotModifiedHeaders(w http.ResponseWriter, etag string) {
	w.Header().Set(httpkit.HeaderCacheControl, avatarCacheControlImmutable)
	w.Header().Set(headerContentTypeOptions, contentTypeOptionsNoSniff)
	w.Header().Set(headerContentSecurityPol, avatarServingCSP)
	w.Header().Set(headerCrossOriginResourcePol, crossOriginResourcePolCross)
	w.Header().Set(headerETag, etag)
}

func writeAvatarResponseHeaders(w http.ResponseWriter, etag string, contentLength int64) {
	writeAvatarNotModifiedHeaders(w, etag)
	w.Header().Set(httpkit.HeaderContentType, mediaTypeImagePNG)
	w.Header().Set(headerContentDisposition, contentDispositionInline)
	w.Header().Set(headerContentLength, strconv.FormatInt(contentLength, 10))
}

func writeAvatarError(ctx context.Context, w http.ResponseWriter, err error) {
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	httpkit.WriteError(ctx, w, err)
}

// ifNoneMatchMatches evaluates RFC 9110 §13.1.2 If-None-Match weak comparison against the canonical quoted ETag.
func ifNoneMatchMatches(values []string, targetETag string) bool {
	for _, raw := range values {
		if matchIfNoneMatchHeader(raw, targetETag) {
			return true
		}
	}
	return false
}

func matchIfNoneMatchHeader(header, targetETag string) bool {
	s := strings.TrimSpace(header)
	if s == "*" {
		return true
	}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		if s[0] == '*' {
			rest := strings.TrimLeft(s[1:], " \t")
			return rest == "" || rest[0] == ','
		}
		s = strings.TrimPrefix(s, "W/")
		if len(s) == 0 || s[0] != '"' {
			return false
		}
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			return false
		}
		tag := s[:end+2]
		rest := strings.TrimLeft(s[end+2:], " \t")
		if rest != "" && rest[0] != ',' {
			return false
		}
		if tag == targetETag {
			return true
		}
		s = rest
	}
	return false
}

func avatarNotFoundError() error {
	return apperr.New(apperr.KindNotFound, public.CodeAvatarNotFound, "avatar not found")
}

func avatarUnavailableError() error {
	return apperr.New(apperr.KindDependency, public.CodeStoreFailed, "avatar storage temporarily unavailable").WithRetryable(true)
}
