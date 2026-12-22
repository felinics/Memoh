package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	sigV4Algorithm   = "AWS4-HMAC-SHA256"
	sigV4Service     = "s3"
	sigV4Terminator  = "aws4_request"
	unsignedPayload  = "UNSIGNED-PAYLOAD"
	emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxSigV4TTL      = 7 * 24 * time.Hour
	maxObjectKeyLen  = 1024
	maxBucketNameLen = 63

	sigV4ISO8601Layout = "20060102T150405Z"
	sigV4DateLayout    = "20060102"
	upperHex           = "0123456789ABCDEF"

	schemeHTTP  = "http"
	schemeHTTPS = "https"
	portHTTP    = "80"
	portHTTPS   = "443"

	asciiControlMax = 0x20
	asciiDEL        = 0x7f

	headerHostLower          = "host"
	headerAmzContentSHA256   = "X-Amz-Content-Sha256"
	headerAmzContentSHA256LC = "x-amz-content-sha256"
	headerAmzDate            = "X-Amz-Date"
	headerAmzDateLC          = "x-amz-date"
	headerAuthorization      = "Authorization"
	queryAmzAlgorithm        = "X-Amz-Algorithm"
	queryAmzCredential       = "X-Amz-Credential" //nolint:gosec // SigV4 query parameter key, not a credential.
	queryAmzDate             = "X-Amz-Date"
	queryAmzExpires          = "X-Amz-Expires"
	queryAmzSignedHeaders    = "X-Amz-SignedHeaders"
	queryAmzSignatureSuffix  = "&X-Amz-Signature="
)

type targetObjectURL struct {
	scheme        string
	authorityHost string // Host[:port] for URL
	canonicalHost string // Host[:nonDefaultPort] for Host header & SigV4
	rawPath       string // Unencoded leading-slash path
	canonicalURI  string // RFC 3986 path-encoded URI
}

func (c *Client) buildTargetURL(base *url.URL, key string) targetObjectURL {
	var authorityHost, rawPath string
	if c.cfg.UsePathStyle {
		authorityHost = base.Host
		rawPath = joinCleanObjectPath(base.Path, c.bucket, key)
	} else {
		authorityHost = c.bucket + "." + base.Host
		rawPath = joinCleanObjectPath(base.Path, key)
	}
	return targetObjectURL{
		scheme:        base.Scheme,
		authorityHost: authorityHost,
		canonicalHost: canonicalHostHeader(base.Scheme, authorityHost),
		rawPath:       rawPath,
		canonicalURI:  uriEncodePath(rawPath),
	}
}

func (c *Client) presignURL(
	method string,
	key string,
	nowUTC time.Time,
	ttl time.Duration,
	extraSignedHeaders map[string]string,
) string {
	target := c.buildTargetURL(c.publicBase, key)
	amzDate := nowUTC.Format(sigV4ISO8601Layout)
	dateShort := nowUTC.Format(sigV4DateLayout)
	scope := dateShort + "/" + c.region + "/" + sigV4Service + "/" + sigV4Terminator
	expiresSec := strconv.FormatInt(int64(ttl/time.Second), parseIntBase)

	headers := make(map[string]string, len(extraSignedHeaders)+1)
	for k, v := range extraSignedHeaders {
		headers[strings.ToLower(strings.TrimSpace(k))] = trimHeaderWhitespace(v)
	}
	headers[headerHostLower] = target.canonicalHost

	canonicalHdrs, signedHdrs := formatCanonicalHeaders(headers)

	queryPairs := [][2]string{
		{queryAmzAlgorithm, sigV4Algorithm},
		{queryAmzCredential, c.accessKeyID + "/" + scope},
		{queryAmzDate, amzDate},
		{queryAmzExpires, expiresSec},
		{queryAmzSignedHeaders, signedHdrs},
	}
	canonicalQuery := encodeCanonicalQuery(queryPairs)

	canonicalReq := strings.Join([]string{
		method,
		target.canonicalURI,
		canonicalQuery,
		canonicalHdrs,
		signedHdrs,
		unsignedPayload,
	}, "\n")

	sig := computeSigV4(c.secretAccessKey, dateShort, c.region, sigV4Service, amzDate, scope, canonicalReq)
	finalQuery := canonicalQuery + queryAmzSignatureSuffix + sig
	return target.scheme + "://" + target.authorityHost + target.canonicalURI + "?" + finalQuery
}

func (c *Client) newSignedRequest(ctx context.Context, method, key string, nowUTC time.Time) (*http.Request, error) {
	return c.newSignedRequestWithBody(ctx, method, key, nowUTC, emptyPayloadHash, nil, http.NoBody, 0)
}

func (c *Client) newSignedRequestWithBody(
	ctx context.Context,
	method string,
	key string,
	nowUTC time.Time,
	payloadHash string,
	extraHeaders map[string]string,
	body io.Reader,
	contentLength int64,
) (*http.Request, error) {
	target := c.buildTargetURL(c.internalBase, key)
	amzDate := nowUTC.Format(sigV4ISO8601Layout)
	dateShort := nowUTC.Format(sigV4DateLayout)
	scope := dateShort + "/" + c.region + "/" + sigV4Service + "/" + sigV4Terminator
	if payloadHash == "" {
		payloadHash = emptyPayloadHash
	}

	headers := make(map[string]string, len(extraHeaders)+3)
	for k, v := range extraHeaders {
		headers[strings.ToLower(strings.TrimSpace(k))] = trimHeaderWhitespace(v)
	}
	headers[headerHostLower] = target.canonicalHost
	headers[headerAmzContentSHA256LC] = payloadHash
	headers[headerAmzDateLC] = amzDate
	canonicalHdrs, signedHdrs := formatCanonicalHeaders(headers)

	authHeader := c.buildAuthorizationHeader(method, target.canonicalURI, canonicalHdrs, signedHdrs, payloadHash, amzDate, dateShort, scope)

	fullURL := target.scheme + "://" + target.authorityHost + target.canonicalURI
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	req.URL.Path = target.rawPath
	req.URL.RawPath = target.canonicalURI
	req.Host = target.canonicalHost
	if contentLength > 0 {
		req.ContentLength = contentLength
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, trimHeaderWhitespace(v))
	}
	req.Header.Set(headerAmzDate, amzDate)
	req.Header.Set(headerAmzContentSHA256, payloadHash)
	req.Header.Set(headerAuthorization, authHeader)
	return req, nil
}

func (c *Client) buildAuthorizationHeader(
	method, canonicalURI, canonicalHdrs, signedHdrs, payloadHash, amzDate, dateShort, scope string,
) string {
	canonicalReq := strings.Join([]string{
		method,
		canonicalURI,
		"",
		canonicalHdrs,
		signedHdrs,
		payloadHash,
	}, "\n")
	sig := computeSigV4(c.secretAccessKey, dateShort, c.region, sigV4Service, amzDate, scope, canonicalReq)
	return fmt.Sprintf(
		"%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		sigV4Algorithm,
		c.accessKeyID,
		scope,
		signedHdrs,
		sig,
	)
}

func computeSigV4(secret, dateShort, region, service, amzDate, scope, canonicalRequest string) string {
	reqDigest := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		sigV4Algorithm,
		amzDate,
		scope,
		hex.EncodeToString(reqDigest[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secret), dateShort)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, sigV4Terminator)
	sig := hmacSHA256(kSigning, stringToSign)
	return hex.EncodeToString(sig)
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func formatCanonicalHeaders(headers map[string]string) (string, string) {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var ch strings.Builder
	for _, k := range keys {
		ch.WriteString(k)
		ch.WriteByte(':')
		ch.WriteString(headers[k])
		ch.WriteByte('\n')
	}
	return ch.String(), strings.Join(keys, ";")
}

func encodeCanonicalQuery(pairs [][2]string) string {
	encoded := make([][2]string, len(pairs))
	for i, kv := range pairs {
		encoded[i] = [2]string{uriEncode(kv[0], true), uriEncode(kv[1], true)}
	}
	slices.SortFunc(encoded, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})

	var sb strings.Builder
	for i, kv := range encoded {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(kv[0])
		sb.WriteByte('=')
		sb.WriteString(kv[1])
	}
	return sb.String()
}

func uriEncodePath(rawPath string) string {
	if rawPath == "" {
		return "/"
	}
	return uriEncode(rawPath, false)
}

// uriEncode implements AWS SigV4 RFC 3986 percent-encoding (uppercase hex, %20 for space).
func uriEncode(input string, encodeSlash bool) string {
	var sb strings.Builder
	sb.Grow(len(input))
	for i := range len(input) {
		b := input[i]
		isUnreserved := (b >= 'A' && b <= 'Z') ||
			(b >= 'a' && b <= 'z') ||
			(b >= '0' && b <= '9') ||
			b == '-' || b == '_' || b == '.' || b == '~'
		if isUnreserved || (b == '/' && !encodeSlash) {
			sb.WriteByte(b)
			continue
		}
		sb.WriteByte('%')
		sb.WriteByte(upperHex[b>>4])
		sb.WriteByte(upperHex[b&0x0f])
	}
	return sb.String()
}

func trimHeaderWhitespace(val string) string {
	fields := strings.Fields(strings.TrimSpace(val))
	return strings.Join(fields, " ")
}

func joinCleanObjectPath(parts ...string) string {
	var segs []string
	for _, p := range parts {
		trimmed := strings.Trim(p, "/")
		if trimmed != "" {
			segs = append(segs, trimmed)
		}
	}
	if len(segs) == 0 {
		return "/"
	}
	return "/" + strings.Join(segs, "/")
}

func canonicalHostHeader(scheme, hostPort string) string {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return strings.ToLower(hostPort)
	}
	if (scheme == schemeHTTP && port == portHTTP) || (scheme == schemeHTTPS && port == portHTTPS) {
		if strings.ContainsRune(host, ':') {
			return "[" + strings.ToLower(host) + "]"
		}
		return strings.ToLower(host)
	}
	if strings.ContainsRune(host, ':') {
		return "[" + strings.ToLower(host) + "]:" + port
	}
	return strings.ToLower(host) + ":" + port
}

func parseBaseEndpoint(field, raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("storage: %s is required", field)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("storage: invalid %s %q", field, raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != schemeHTTP && scheme != schemeHTTPS {
		return nil, fmt.Errorf("storage: %s must use http:// or https:// scheme, got %q", field, u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("storage: %s must not contain credentials, query, or fragment", field)
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func validateObjectKey(key string) error {
	if key == "" {
		return apperr.FieldError(CodeInvalidKey, "object key is required", "key", apperr.ViolationRequired, "object key is required")
	}
	if len(key) > maxObjectKeyLen {
		return apperr.FieldErrorWithParams(
			CodeInvalidKey,
			"object key must be valid non-empty UTF-8 <= 1024 bytes",
			"key",
			apperr.ViolationMaxLength,
			"must not exceed 1024 bytes",
			map[string]string{paramMax: strconv.Itoa(maxObjectKeyLen)},
		)
	}
	if !utf8.ValidString(key) {
		return apperr.FieldError(CodeInvalidKey, "object key must be valid non-empty UTF-8 <= 1024 bytes", "key", apperr.ViolationInvalidCharacters, "must be valid UTF-8")
	}
	if strings.HasPrefix(key, "/") || strings.HasPrefix(key, `\`) || strings.HasSuffix(key, "/") {
		return apperr.FieldError(CodeInvalidKey, "object key must not start or end with a slash", "key", apperr.ViolationInvalidFormat, "must not start or end with a slash")
	}
	for i := range len(key) {
		b := key[i]
		if b < asciiControlMax || b == asciiDEL || b == '\\' {
			return apperr.FieldError(CodeInvalidKey, "object key contains forbidden control or backslash characters", "key", apperr.ViolationInvalidCharacters, "must not contain control or backslash characters")
		}
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return apperr.FieldError(CodeInvalidKey, "object key must not contain empty or traversal path segments", "key", apperr.ViolationInvalidFormat, "must not contain empty or traversal path segments")
		}
	}
	return nil
}

func normalizeMediaType(raw string) string {
	base, _, _ := strings.Cut(raw, ";")
	return strings.ToLower(strings.TrimSpace(base))
}

func isSafeScopeToken(s string) bool {
	for i := range len(s) {
		b := s[i]
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
		if !ok {
			return false
		}
	}
	return len(s) > 0
}

func isValidBucketName(bucket string) bool {
	if len(bucket) < 1 || len(bucket) > maxBucketNameLen || bucket == "." || bucket == ".." || strings.Contains(bucket, "..") {
		return false
	}
	for i := range len(bucket) {
		if !isBucketNameByte(bucket[i]) {
			return false
		}
	}
	return true
}

func isBucketNameByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_' || b == '.'
}
