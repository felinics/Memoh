package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Error codes returned by kernel/storage operations via *apperr.Error.
const (
	// CodeInvalidKey indicates an invalid or unsafe object key.
	CodeInvalidKey = "storage.invalid_key"
	// CodeInvalidContentLength indicates a missing body, negative or mismatched content length, or non-positive presign length.
	CodeInvalidContentLength = "storage.invalid_content_length"
	// CodeUploadTooLarge indicates the declared upload exceeds MaxUploadBytes.
	CodeUploadTooLarge = "storage.upload_too_large"
	// CodeUnsupportedContentType indicates an empty, malformed, or disallowed MIME type.
	CodeUnsupportedContentType = "storage.unsupported_content_type"
	// CodeInvalidMetadata indicates optional object metadata headers contain invalid control characters or UTF-8.
	CodeInvalidMetadata = "storage.invalid_metadata"
	// CodeInvalidPresignTTL indicates a presign TTL outside [1s, MaxPresignTTL].
	CodeInvalidPresignTTL = "storage.invalid_presign_ttl"
	// CodeObjectNotFound indicates the target object does not exist in storage.
	CodeObjectNotFound = "storage.object_not_found"
	// CodeAccessDenied indicates the storage backend rejected credentials or permissions.
	CodeAccessDenied = "storage.access_denied"
	// CodeUpstreamFailed indicates an unexpected transport or upstream object storage failure.
	CodeUpstreamFailed = "storage.upstream_failed"
)

const (
	spanPresignPut = "blob.presign_put"
	spanPresignGet = "blob.presign_get"
	spanPut        = "blob.put"
	spanGet        = "blob.get"
	spanHead       = "blob.head"
	spanDelete     = "blob.delete"

	opPresignPut = "presign_put"
	opPresignGet = "presign_get"
	opPut        = "put"
	opGet        = "get"
	opHead       = "head"
	opDelete     = "delete"

	attrBlobOperation = "blob.operation"
	attrBlobDriver    = "blob.driver"
	attrBlobBucket    = "blob.bucket"
	attrOutcome       = "outcome"
	outcomeOK         = "ok"
	outcomeError      = "error"

	headerContentTypeCanonical     = "Content-Type"
	headerContentLengthCanonical   = "Content-Length"
	headerLastModifiedCanonical    = "Last-Modified"
	headerETagCanonical            = "ETag"
	signedHeaderCacheControl       = "cache-control"
	signedHeaderContentDisposition = "content-disposition"
	signedHeaderContentType        = "content-type"
	signedHeaderContentLength      = "content-length"

	maxErrorDrainBytes = 4096
	parseIntBase       = 10
	parseInt64Bits     = 64
	paramMin           = "min"
	paramMax           = "max"
)

var _ Store = (*Client)(nil)

// Store abstracts server-side object storage operations across S3-compatible and local filesystem drivers.
type Store interface {
	// PutObject uploads or replaces an object with exact byte length, content type, and optional HTTP metadata.
	PutObject(ctx context.Context, in PutObjectInput) error
	// GetObject opens an object stream along with its metadata. Callers must close the returned io.ReadCloser on success.
	GetObject(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	// HeadObject fetches object metadata without transferring the object body.
	HeadObject(ctx context.Context, key string) (ObjectInfo, error)
	// DeleteObject removes an object by key.
	DeleteObject(ctx context.Context, key string) error
}

// PutObjectInput specifies the object key, content type, payload reader, exact byte length,
// and optional HTTP caching or disposition metadata for a server-side PutObject upload.
type PutObjectInput struct {
	// Key is the target object key within the configured storage namespace.
	Key string
	// ContentType is the MIME type stored with the object and checked against AllowedContentTypes.
	ContentType string
	// Body supplies the object bytes to upload; it must be non-nil.
	Body io.Reader
	// ContentLength is the exact byte length expected from Body (0 <= ContentLength <= MaxUploadBytes).
	ContentLength int64
	// CacheControl optionally sets the Cache-Control header stored on S3-compatible backends.
	CacheControl string
	// ContentDisposition optionally sets the Content-Disposition header stored on S3-compatible backends.
	ContentDisposition string
}

type validatedPutMeta struct {
	contentType        string
	cacheControl       string
	contentDisposition string
}

// PresignPutInput specifies the object key, exact content type, exact byte length, and optional TTL for a presigned PUT upload.
type PresignPutInput struct {
	// Key is the target object key within the configured bucket.
	Key string
	// ContentType is the exact MIME type bound to the SigV4 signature.
	ContentType string
	// ContentLength is the exact upload byte length bound to the SigV4 signature.
	ContentLength int64
	// TTL overrides DefaultPresignTTL when positive.
	TTL time.Duration
}

// PresignedRequest holds a browser- or client-ready SigV4 presigned HTTP URL, required request headers, and expiration timestamp.
type PresignedRequest struct {
	// Method is the HTTP method permitted by the presigned URL.
	Method string
	// URL is the signed HTTPS/HTTP presigned URL.
	URL string
	// Headers lists required HTTP headers that callers must send with the presigned request.
	Headers http.Header
	// ExpiresAt is the UTC expiration timestamp of the presigned signature.
	ExpiresAt time.Time
}

// ObjectInfo summarizes object metadata returned by HeadObject.
type ObjectInfo struct {
	// Key is the object key within the bucket.
	Key string
	// ContentLength is the stored object size in bytes.
	ContentLength int64
	// ContentType is the stored MIME type reported by the storage backend.
	ContentType string
	// ETag is the unquoted entity tag reported by the storage backend.
	ETag string
	// LastModified is the UTC last-modified timestamp reported by the storage backend.
	LastModified time.Time
}

// PresignPut generates an AWS SigV4 query-authenticated PUT URL bound to Content-Type and Content-Length.
func (c *Client) PresignPut(ctx context.Context, in PresignPutInput) (PresignedRequest, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanPresignPut, c.spanOptions(opPresignPut, trace.SpanKindInternal)...)
	defer span.End()

	req, err := c.presignPut(in)
	c.recordOperation(ctx, span, start, opPresignPut, err)
	return req, err
}

// PresignGet generates an AWS SigV4 query-authenticated GET URL for downloading key within ttl.
func (c *Client) PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanPresignGet, c.spanOptions(opPresignGet, trace.SpanKindInternal)...)
	defer span.End()

	req, err := c.presignGet(key, ttl)
	c.recordOperation(ctx, span, start, opPresignGet, err)
	return req, err
}

// PutObject uploads in.Body with exact in.ContentLength, in.ContentType, and optional Cache-Control / Content-Disposition
// headers to in.Key using SigV4 header authentication.
func (c *Client) PutObject(ctx context.Context, in PutObjectInput) error {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanPut, c.spanOptions(opPut, trace.SpanKindClient)...)
	defer span.End()

	err := c.putObject(ctx, in)
	c.recordOperation(ctx, span, start, opPut, err)
	return err
}

// GetObject downloads key and its metadata from the internal endpoint using SigV4 header authentication.
// Callers are responsible for closing the returned io.ReadCloser when err == nil.
func (c *Client) GetObject(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanGet, c.spanOptions(opGet, trace.SpanKindClient)...)
	defer span.End()

	body, info, err := c.getObject(ctx, key)
	c.recordOperation(ctx, span, start, opGet, err)
	return body, info, err
}

// HeadObject fetches object metadata from the internal endpoint using SigV4 header authentication.
func (c *Client) HeadObject(ctx context.Context, key string) (ObjectInfo, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanHead, c.spanOptions(opHead, trace.SpanKindClient)...)
	defer span.End()

	info, err := c.headObject(ctx, key)
	c.recordOperation(ctx, span, start, opHead, err)
	return info, err
}

// DeleteObject deletes key from the internal endpoint using SigV4 header authentication.
func (c *Client) DeleteObject(ctx context.Context, key string) error {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := c.tracer.Start(ctx, spanDelete, c.spanOptions(opDelete, trace.SpanKindClient)...)
	defer span.End()

	err := c.deleteObject(ctx, key)
	c.recordOperation(ctx, span, start, opDelete, err)
	return err
}

func (c *Client) presignPut(in PresignPutInput) (PresignedRequest, error) {
	if err := validateObjectKey(in.Key); err != nil {
		return PresignedRequest{}, err
	}
	rawCT, err := c.validateUploadMeta(in.ContentType, in.ContentLength)
	if err != nil {
		return PresignedRequest{}, err
	}

	ttl, err := c.resolvePresignTTL(in.TTL)
	if err != nil {
		return PresignedRequest{}, err
	}

	nowUTC := c.now().UTC()
	lenStr := strconv.FormatInt(in.ContentLength, parseIntBase)
	signedURL := c.presignURL(http.MethodPut, in.Key, nowUTC, ttl, map[string]string{
		signedHeaderContentLength: lenStr,
		signedHeaderContentType:   rawCT,
	})

	hdrs := make(http.Header, 2)
	hdrs.Set(headerContentTypeCanonical, rawCT)
	hdrs.Set(headerContentLengthCanonical, lenStr)

	return PresignedRequest{
		Method:    http.MethodPut,
		URL:       signedURL,
		Headers:   hdrs,
		ExpiresAt: nowUTC.Add(ttl),
	}, nil
}

func (c *Client) presignGet(key string, ttl time.Duration) (PresignedRequest, error) {
	if err := validateObjectKey(key); err != nil {
		return PresignedRequest{}, err
	}
	resolvedTTL, err := c.resolvePresignTTL(ttl)
	if err != nil {
		return PresignedRequest{}, err
	}

	nowUTC := c.now().UTC()
	signedURL := c.presignURL(http.MethodGet, key, nowUTC, resolvedTTL, nil)

	return PresignedRequest{
		Method:    http.MethodGet,
		URL:       signedURL,
		Headers:   make(http.Header),
		ExpiresAt: nowUTC.Add(resolvedTTL),
	}, nil
}

func (c *Client) putObject(ctx context.Context, in PutObjectInput) error {
	meta, err := validatePutObjectInput(in, c.cfg.MaxUploadBytes, c.allowedContentTypes)
	if err != nil {
		return err
	}

	extraHeaders := make(map[string]string, 3)
	extraHeaders[signedHeaderContentType] = meta.contentType
	if meta.cacheControl != "" {
		extraHeaders[signedHeaderCacheControl] = meta.cacheControl
	}
	if meta.contentDisposition != "" {
		extraHeaders[signedHeaderContentDisposition] = meta.contentDisposition
	}

	payloadHash := unsignedPayload
	var bodyReader io.Reader
	if in.ContentLength == 0 {
		if emptyErr := ensureEmptyBody(in.Body); emptyErr != nil {
			return emptyErr
		}
		payloadHash = emptyPayloadHash
		bodyReader = http.NoBody
	} else {
		bodyReader = io.LimitReader(in.Body, in.ContentLength)
	}

	httpReq, err := c.newSignedRequestWithBody(
		ctx,
		http.MethodPut,
		in.Key,
		c.now().UTC(),
		payloadHash,
		extraHeaders,
		bodyReader,
		in.ContentLength,
	)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, CodeUpstreamFailed, "failed to construct put object request")
	}

	resp, doErr := c.httpClient.Do(httpReq) // #nosec G704 -- target endpoint is validated startup configuration, never user-supplied URL
	if doErr != nil {
		return apperr.Wrap(doErr, apperr.KindDependency, CodeUpstreamFailed, "object storage put request failed").WithRetryable(true)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrainBytes))
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	default:
		return mapUnexpectedStatus(opPut, resp.StatusCode)
	}
}

func (c *Client) getObject(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := validateObjectKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}

	httpReq, err := c.newSignedRequest(ctx, http.MethodGet, key, c.now().UTC())
	if err != nil {
		return nil, ObjectInfo{}, apperr.Wrap(err, apperr.KindInternal, CodeUpstreamFailed, "failed to construct get object request")
	}

	resp, doErr := c.httpClient.Do(httpReq) // #nosec G704 -- target endpoint is validated startup configuration, never user-supplied URL
	if doErr != nil {
		return nil, ObjectInfo{}, apperr.Wrap(doErr, apperr.KindDependency, CodeUpstreamFailed, "object storage get request failed").WithRetryable(true)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrainBytes))
		_ = resp.Body.Close()
		return nil, ObjectInfo{}, mapUnexpectedStatus(opGet, resp.StatusCode)
	}
	return resp.Body, parseObjectInfo(key, resp), nil
}

func (c *Client) headObject(ctx context.Context, key string) (ObjectInfo, error) {
	if err := validateObjectKey(key); err != nil {
		return ObjectInfo{}, err
	}

	httpReq, err := c.newSignedRequest(ctx, http.MethodHead, key, c.now().UTC())
	if err != nil {
		return ObjectInfo{}, apperr.Wrap(err, apperr.KindInternal, CodeUpstreamFailed, "failed to construct head object request")
	}

	resp, doErr := c.httpClient.Do(httpReq) // #nosec G704 -- target endpoint is validated startup configuration, never user-supplied URL
	if doErr != nil {
		return ObjectInfo{}, apperr.Wrap(doErr, apperr.KindDependency, CodeUpstreamFailed, "object storage head request failed").WithRetryable(true)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusOK {
		return parseObjectInfo(key, resp), nil
	}
	return ObjectInfo{}, mapUnexpectedStatus(opHead, resp.StatusCode)
}

func (c *Client) deleteObject(ctx context.Context, key string) error {
	if err := validateObjectKey(key); err != nil {
		return err
	}

	httpReq, err := c.newSignedRequest(ctx, http.MethodDelete, key, c.now().UTC())
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, CodeUpstreamFailed, "failed to construct delete object request")
	}

	resp, doErr := c.httpClient.Do(httpReq) // #nosec G704 -- target endpoint is validated startup configuration, never user-supplied URL
	if doErr != nil {
		return apperr.Wrap(doErr, apperr.KindDependency, CodeUpstreamFailed, "object storage delete request failed").WithRetryable(true)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrainBytes))
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	default:
		return mapUnexpectedStatus(opDelete, resp.StatusCode)
	}
}

func (c *Client) spanOptions(opName string, kind trace.SpanKind) []trace.SpanStartOption {
	return []trace.SpanStartOption{
		trace.WithSpanKind(kind),
		trace.WithAttributes(
			attribute.String(attrBlobOperation, opName),
			attribute.String(attrBlobDriver, DriverS3),
			attribute.String(attrBlobBucket, c.bucket),
		),
	}
}

func (c *Client) recordOperation(ctx context.Context, span trace.Span, start time.Time, opName string, opErr error) {
	durSeconds := time.Since(start).Seconds()
	outcomeVal := outcomeOK
	if opErr != nil {
		outcomeVal = outcomeError
		span.RecordError(sanitizeSpanError(opErr))
		span.SetStatus(codes.Error, "blob_operation_failed")
	}

	metricOpt := metric.WithAttributes(
		attribute.String(attrBlobOperation, opName),
		attribute.String(attrBlobDriver, DriverS3),
		attribute.String(attrBlobBucket, c.bucket),
		attribute.String(attrOutcome, outcomeVal),
	)
	if c.durationHist != nil {
		c.durationHist.Record(ctx, durSeconds, metricOpt)
	}
	if c.opCounter != nil {
		c.opCounter.Add(ctx, 1, metricOpt)
	}
}

func (c *Client) validateUploadMeta(contentType string, contentLength int64) (string, error) {
	if contentLength <= 0 {
		return "", apperr.FieldErrorWithParams(
			CodeInvalidContentLength,
			"content_length must be positive",
			"content_length",
			apperr.ViolationMinValue,
			"must be greater than 0",
			map[string]string{paramMin: "1"},
		)
	}
	if contentLength > c.cfg.MaxUploadBytes {
		return "", apperr.FieldErrorWithParams(
			CodeUploadTooLarge,
			fmt.Sprintf("content_length exceeds maximum allowed upload size (%d bytes)", c.cfg.MaxUploadBytes),
			"content_length",
			apperr.ViolationMaxValue,
			"exceeds maximum allowed upload size",
			map[string]string{paramMax: strconv.FormatInt(c.cfg.MaxUploadBytes, 10)},
		)
	}
	return validateContentType(contentType, c.allowedContentTypes)
}

func (c *Client) resolvePresignTTL(ttl time.Duration) (time.Duration, error) {
	if ttl == 0 {
		ttl = c.cfg.DefaultPresignTTL
	}
	maxTTL := min(c.cfg.MaxPresignTTL, maxSigV4TTL)
	if ttl < time.Second || ttl > maxTTL {
		return 0, apperr.FieldErrorWithParams(
			CodeInvalidPresignTTL,
			"presign ttl is outside allowed bounds",
			"ttl",
			apperr.ViolationOutOfRange,
			"must be within allowed presign TTL bounds",
			map[string]string{
				"min_seconds": "1",
				"max_seconds": strconv.FormatInt(int64(maxTTL/time.Second), 10),
			},
		)
	}
	return ttl.Truncate(time.Second), nil
}

func validatePutObjectInput(in PutObjectInput, maxUploadBytes int64, allowedContentTypes []string) (validatedPutMeta, error) {
	if err := validateObjectKey(in.Key); err != nil {
		return validatedPutMeta{}, err
	}
	if in.ContentLength < 0 {
		return validatedPutMeta{}, apperr.FieldErrorWithParams(
			CodeInvalidContentLength,
			"content_length must be non-negative",
			"content_length",
			apperr.ViolationMinValue,
			"must be greater than or equal to 0",
			map[string]string{paramMin: "0"},
		)
	}
	if in.ContentLength > maxUploadBytes {
		return validatedPutMeta{}, apperr.FieldErrorWithParams(
			CodeUploadTooLarge,
			fmt.Sprintf("content_length exceeds maximum allowed upload size (%d bytes)", maxUploadBytes),
			"content_length",
			apperr.ViolationMaxValue,
			"exceeds maximum allowed upload size",
			map[string]string{paramMax: strconv.FormatInt(maxUploadBytes, 10)},
		)
	}
	rawCT, err := validateContentType(in.ContentType, allowedContentTypes)
	if err != nil {
		return validatedPutMeta{}, err
	}
	if in.Body == nil {
		return validatedPutMeta{}, apperr.FieldError(CodeInvalidContentLength, "object body is required", "body", apperr.ViolationRequired, "object body is required")
	}
	cacheControl, err := validateOptionalHeaderValue("cache_control", in.CacheControl)
	if err != nil {
		return validatedPutMeta{}, err
	}
	contentDisp, err := validateOptionalHeaderValue("content_disposition", in.ContentDisposition)
	if err != nil {
		return validatedPutMeta{}, err
	}
	return validatedPutMeta{
		contentType:        rawCT,
		cacheControl:       cacheControl,
		contentDisposition: contentDisp,
	}, nil
}

func validateContentType(contentType string, allowedContentTypes []string) (string, error) {
	if hasControlChars(contentType) {
		return "", apperr.FieldError(CodeUnsupportedContentType, "content_type contains forbidden control characters", "content_type", apperr.ViolationInvalidCharacters, "must not contain control characters")
	}
	rawCT := strings.TrimSpace(contentType)
	normCT := normalizeMediaType(rawCT)
	if rawCT == "" {
		return "", apperr.FieldError(CodeUnsupportedContentType, "content_type is required", "content_type", apperr.ViolationRequired, "content_type is required")
	}
	if normCT == "" || !strings.ContainsRune(normCT, '/') {
		return "", apperr.FieldError(CodeUnsupportedContentType, "content_type is required", "content_type", apperr.ViolationInvalidFormat, "must be a valid media type")
	}
	if !contentTypeMatchesAllowlist(allowedContentTypes, normCT) {
		return "", apperr.FieldError(CodeUnsupportedContentType, "content_type is not permitted", "content_type", apperr.ViolationNotAllowed, "content_type is not permitted")
	}
	return rawCT, nil
}

func validateOptionalHeaderValue(field, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !utf8.ValidString(raw) {
		return "", apperr.FieldError(CodeInvalidMetadata, field+" must be valid UTF-8", field, apperr.ViolationInvalidCharacters, "must be valid UTF-8")
	}
	if hasControlChars(raw) {
		return "", apperr.FieldError(CodeInvalidMetadata, field+" contains forbidden control characters", field, apperr.ViolationInvalidCharacters, "must not contain control characters")
	}
	return strings.TrimSpace(raw), nil
}

func hasControlChars(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < asciiControlMax || b == asciiDEL {
			return true
		}
	}
	return false
}

func ensureEmptyBody(body io.Reader) error {
	var probe [1]byte
	n, err := body.Read(probe[:])
	if n > 0 {
		return apperr.FieldError(
			CodeInvalidContentLength,
			"object body length does not match declared content_length",
			"content_length",
			apperr.ViolationMismatch,
			"body length must match content_length",
		)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return apperr.Wrap(err, apperr.KindDependency, CodeUpstreamFailed, "failed to read object body").WithRetryable(true)
	}
	return nil
}

func sanitizeSpanError(err error) error {
	if err == nil {
		return nil
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return errors.New(ae.Code + ": " + ae.Message)
	}
	return errors.New("blob operation failed")
}

func contentTypeMatchesAllowlist(allowedList []string, normCT string) bool {
	if len(allowedList) == 0 {
		return true
	}
	for _, allowed := range allowedList {
		if allowed == "*/*" || allowed == normCT {
			return true
		}
		if prefix, ok := strings.CutSuffix(allowed, "/*"); ok {
			if strings.HasPrefix(normCT, prefix+"/") {
				return true
			}
		}
	}
	return false
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func parseObjectInfo(key string, resp *http.Response) ObjectInfo {
	contentLen := max(resp.ContentLength, 0)
	if rawLen := strings.TrimSpace(resp.Header.Get(headerContentLengthCanonical)); rawLen != "" {
		if parsed, pErr := strconv.ParseInt(rawLen, parseIntBase, parseInt64Bits); pErr == nil && parsed >= 0 {
			contentLen = parsed
		}
	}
	var lastMod time.Time
	if rawMod := strings.TrimSpace(resp.Header.Get(headerLastModifiedCanonical)); rawMod != "" {
		if parsedMod, mErr := http.ParseTime(rawMod); mErr == nil {
			lastMod = parsedMod.UTC()
		}
	}
	return ObjectInfo{
		Key:           key,
		ContentLength: contentLen,
		ContentType:   strings.TrimSpace(resp.Header.Get(headerContentTypeCanonical)),
		ETag:          strings.Trim(strings.TrimSpace(resp.Header.Get(headerETagCanonical)), `"`),
		LastModified:  lastMod,
	}
}

func mapUnexpectedStatus(op string, statusCode int) error {
	switch statusCode {
	case http.StatusNotFound:
		return apperr.New(apperr.KindNotFound, CodeObjectNotFound, "object not found")
	case http.StatusUnauthorized, http.StatusForbidden:
		return apperr.New(apperr.KindPermissionDenied, CodeAccessDenied, "object storage access denied")
	default:
		cause := fmt.Errorf("unexpected status %d", statusCode)
		return apperr.Wrap(cause, apperr.KindDependency, CodeUpstreamFailed, fmt.Sprintf("object storage %s returned unexpected status", op)).WithRetryable(true)
	}
}
