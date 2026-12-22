package avatar

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

const (
	// IngestTimeout bounds external IdP avatar fetches during signup so slow upstream CDNs never stall registration.
	IngestTimeout = 5 * time.Second
	// MaxIngestRedirects caps HTTPS-to-HTTPS CDN redirects during IdP avatar ingest.
	MaxIngestRedirects = 3
	// CacheControlImmutable is the immutable 1-year Cache-Control header stored on uploaded avatar objects.
	CacheControlImmutable = "public, max-age=31536000, immutable"
	// ContentDispositionInline is the inline Content-Disposition header stored on uploaded avatar objects.
	ContentDispositionInline = "inline"

	ingestDialTimeout           = 3 * time.Second
	ingestTLSHandshakeTimeout   = 3 * time.Second
	ingestResponseHeaderTimeout = 3 * time.Second
	ingestIdleConnTimeout       = 30 * time.Second
	ingestMaxIdleConns          = 16
	ingestMaxIdleConnsPerHost   = 4
	deleteBestEffortTimeout     = 5 * time.Second
)

var _ ports.AvatarStore = (*Store)(nil)

// Option customizes Store construction (for example injecting a test HTTP client).
type Option func(*Store)

// Store implements ports.AvatarStore backed by a dedicated IAM storage.Store and an SSRF-hardened ingest HTTP client.
type Store struct {
	storage      storage.Store
	ingestClient *http.Client
	logger       *slog.Logger
}

// WithIngestHTTPClient overrides the default SSRF-hardened outbound HTTP client used by FetchAndProcess.
func WithIngestHTTPClient(hc *http.Client) Option {
	return func(s *Store) {
		if hc != nil {
			cloned := *hc
			if cloned.CheckRedirect == nil {
				cloned.CheckRedirect = validateIngestRedirect
			}
			s.ingestClient = &cloned
		}
	}
}

// NewStore constructs a Store wrapping storageStore with an SSRF-hardened outbound ingest client.
// Returns nil when storageStore is nil so callers can treat nil as avatar upload disabled.
func NewStore(storageStore storage.Store, logger *slog.Logger, opts ...Option) *Store {
	if storageStore == nil {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Store{
		storage:      storageStore,
		ingestClient: newDefaultIngestClient(),
		logger:       logger,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func newDefaultIngestClient() *http.Client {
	// Suppress otelhttp's raw url.full span so signed IdP avatar query parameters never leak into traces.
	hc := httpclient.NewUntrusted(
		httpclient.Config{
			Timeout:               IngestTimeout,
			DialTimeout:           ingestDialTimeout,
			TLSHandshakeTimeout:   ingestTLSHandshakeTimeout,
			ResponseHeaderTimeout: ingestResponseHeaderTimeout,
			IdleConnTimeout:       ingestIdleConnTimeout,
			MaxIdleConns:          ingestMaxIdleConns,
			MaxIdleConnsPerHost:   ingestMaxIdleConnsPerHost,
		},
		otelhttp.WithTracerProvider(tracenoop.NewTracerProvider()),
	)
	hc.CheckRedirect = validateIngestRedirect
	return hc
}

func validateIngestRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > MaxIngestRedirects {
		return errors.New("avatar ingest exceeded maximum redirect hops")
	}
	if req == nil || req.URL == nil {
		return errors.New("avatar ingest redirect missing URL")
	}
	// Strip Referer before following HTTPS->HTTPS redirects so signed source query parameters never leak to third-party CDNs.
	req.Header.Del("Referer")
	if err := validateIngestURL(req.URL.String()); err != nil {
		return err
	}
	return nil
}

func validateIngestURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("empty avatar ingest URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return errors.New("invalid avatar ingest URL")
	}
	if !strings.EqualFold(parsed.Scheme, httpkit.SchemeHTTPS) {
		return errors.New("avatar ingest URL must use https")
	}
	if err := httpclient.ValidateExternalURL(trimmed, false); err != nil {
		return fmt.Errorf("avatar ingest URL rejected: %w", redactURLError(err))
	}
	return nil
}

// Process validates declared content type (when provided) and sanitizes raw image bytes into a 256x256 PNG.
func (*Store) Process(ctx context.Context, raw []byte, declaredContentType string) ([]byte, error) {
	if err := ValidateDeclaredContentType(declaredContentType); err != nil {
		return nil, err
	}
	return ProcessContext(ctx, raw)
}

// NewUserKey allocates a versioned object key under users/<user_id>/<uuidv7>.png.
func (*Store) NewUserKey(userID public.UserID) (string, error) {
	return NewUserKey(userID)
}

// NewTenantKey allocates a versioned object key under tenants/<tenant_id>/<uuidv7>.png.
func (*Store) NewTenantKey(tenantID public.TenantID) (string, error) {
	return NewTenantKey(tenantID)
}

// ValidatePath validates raw HTTP route segments and returns the canonical object key.
func (*Store) ValidatePath(kind, id, file string) (string, error) {
	return ValidatePath(kind, id, file)
}

// Put uploads sanitized PNG bytes with immutable Cache-Control and inline Content-Disposition metadata
// to the validated avatar object key.
// Underlying storage failures (including 403 access_denied or bucket misconfiguration) are mapped to a
// sanitized retryable 503 dependency error so storage details never masquerade as customer RBAC denials.
func (s *Store) Put(ctx context.Context, key string, pngBytes []byte) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if err := s.storage.PutObject(ctx, storage.PutObjectInput{
		Key:                key,
		ContentType:        OutputContentType,
		Body:               bytes.NewReader(pngBytes),
		ContentLength:      int64(len(pngBytes)),
		CacheControl:       CacheControlImmutable,
		ContentDisposition: ContentDispositionInline,
	}); err != nil {
		s.logger.WarnContext(ctx, "iam_avatar_put_failed", slog.String("error", err.Error()))
		return avatarStorageUnavailableError()
	}
	return nil
}

// Head checks stored avatar object metadata without fetching the object body.
func (s *Store) Head(ctx context.Context, key string) (int64, error) {
	if err := ValidateKey(key); err != nil {
		return 0, err
	}
	info, err := s.storage.HeadObject(ctx, key)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == storage.CodeObjectNotFound {
			return 0, apperr.New(apperr.KindNotFound, public.CodeAvatarNotFound, "avatar not found")
		}
		s.logger.WarnContext(ctx, "iam_avatar_head_failed", slog.String("error", err.Error()))
		return 0, avatarStorageUnavailableError()
	}
	return info.ContentLength, nil
}

// Open fetches a stored avatar PNG stream and byte length by validated object key.
// Missing objects return 404 iam.avatar_not_found; all other storage failures (including 403 access_denied)
// are mapped to a sanitized retryable 503 dependency error so storage details never leak to public callers.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ValidateKey(key); err != nil {
		return nil, 0, err
	}
	body, info, err := s.storage.GetObject(ctx, key)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == storage.CodeObjectNotFound {
			return nil, 0, apperr.New(apperr.KindNotFound, public.CodeAvatarNotFound, "avatar not found")
		}
		s.logger.WarnContext(ctx, "iam_avatar_open_failed", slog.String("error", err.Error()))
		return nil, 0, avatarStorageUnavailableError()
	}
	return body, info.ContentLength, nil
}

// Delete removes an avatar object idempotently (404 not found is treated as already deleted)
// and returns transient storage failures so background River workers can retry reliably.
func (s *Store) Delete(ctx context.Context, key string) error {
	if s == nil || key == "" {
		return nil
	}
	if err := ValidateKey(key); err != nil {
		s.logger.WarnContext(ctx, "iam_avatar_delete_skipped_invalid_key", slog.String("error", err.Error()))
		return nil
	}
	if err := s.storage.DeleteObject(ctx, key); err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == storage.CodeObjectNotFound {
			return nil
		}
		return err
	}
	return nil
}

// DeleteBestEffort removes an old or rolled-back avatar object without failing the caller.
func (s *Store) DeleteBestEffort(ctx context.Context, key string) {
	if s == nil || key == "" {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteBestEffortTimeout)
	defer cancel()

	if err := s.Delete(delCtx, key); err != nil {
		s.logger.WarnContext(delCtx, "iam_avatar_delete_failed", slog.String("error", err.Error()))
	}
}

func avatarStorageUnavailableError() error {
	return apperr.New(apperr.KindDependency, public.CodeStoreFailed, "avatar storage temporarily unavailable").WithRetryable(true)
}

// FetchAndProcess downloads an external HTTPS avatar URL via the SSRF-hardened client with a 5s timeout
// and 2 MiB body cap, then sanitizes and re-encodes it into a 256x256 PNG.
func (s *Store) FetchAndProcess(ctx context.Context, rawURL string) ([]byte, error) {
	trimmed := strings.TrimSpace(rawURL)
	if err := validateIngestURL(trimmed); err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, IngestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, fmt.Errorf("construct avatar ingest request: %w", redactURLError(err))
	}
	req.Header.Set(httpkit.HeaderAccept, "image/png, image/jpeg, image/webp, image/gif")

	resp, err := s.ingestClient.Do(req) // #nosec G704 -- URL validated strictly as https and dialed through ssrfDialControl.
	if err != nil {
		return nil, fmt.Errorf("fetch external avatar: %w", redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("external avatar returned unexpected status %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxInputBytes {
		return nil, avatarTooLargeError()
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read external avatar body: %w", redactURLError(err))
	}
	if len(raw) > MaxInputBytes {
		return nil, avatarTooLargeError()
	}
	return ProcessContext(reqCtx, raw)
}

func redactURLError(err error) error {
	if err == nil {
		return nil
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return &url.Error{
			Op:  ue.Op,
			URL: redactURLForLog(ue.URL),
			Err: redactURLError(ue.Err),
		}
	}
	return err
}

func redactURLForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}
