package storage_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/storage"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestAWSSigV4CanonicalPresignVector(t *testing.T) {
	t.Parallel()

	// Official AWS S3 Signature Version 4 documentation vector:
	// GET https://examplebucket.s3.amazonaws.com/test.txt at 2013-05-24T00:00:00Z, Expires=86400.
	fixedTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

	cfg := storage.DefaultConfig()
	cfg.Endpoint = "https://s3.amazonaws.com"
	cfg.Region = "us-east-1"
	cfg.Bucket = "examplebucket"
	cfg.AccessKeyID = "AKIAIOSFODNN7EXAMPLE"
	cfg.SecretAccessKey = config.NewSecret("wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	cfg.UsePathStyle = false
	cfg.DefaultPresignTTL = 15 * time.Minute
	cfg.MaxPresignTTL = 48 * time.Hour

	client, err := storage.New(cfg, storage.WithClock(func() time.Time { return fixedTime }))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}

	presigned, err := client.PresignGet(t.Context(), "test.txt", 24*time.Hour)
	if err != nil {
		t.Fatalf("PresignGet failed: %v", err)
	}

	const wantURL = "https://examplebucket.s3.amazonaws.com/test.txt?" +
		"X-Amz-Algorithm=AWS4-HMAC-SHA256&" +
		"X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&" +
		"X-Amz-Date=20130524T000000Z&" +
		"X-Amz-Expires=86400&" +
		"X-Amz-SignedHeaders=host&" +
		"X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"

	if presigned.URL != wantURL {
		t.Fatalf("PresignGet URL mismatch:\n got: %s\nwant: %s", presigned.URL, wantURL)
	}
	if presigned.Method != http.MethodGet {
		t.Fatalf("Method = %q, want GET", presigned.Method)
	}
	if !presigned.ExpiresAt.Equal(fixedTime.Add(24 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want %v", presigned.ExpiresAt, fixedTime.Add(24*time.Hour))
	}
}

func TestConfigValidatePresignGuardrailsAndPublicEndpointOverride(t *testing.T) {
	t.Parallel()

	badCfg := storage.DefaultConfig()
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Validate to fail when endpoint/bucket/credentials are missing")
	}

	cfg := storage.DefaultConfig()
	cfg.Endpoint = "http://minio.internal:9000"
	cfg.PublicEndpoint = "https://files.example.com"
	cfg.Region = "auto"
	cfg.Bucket = "tenant-assets"
	cfg.AccessKeyID = "minioadmin"
	cfg.SecretAccessKey = config.NewSecret("super-secret-storage-key")
	cfg.UsePathStyle = true
	cfg.MaxUploadBytes = 1024
	cfg.MaxPresignTTL = 30 * time.Minute
	cfg.DefaultPresignTTL = 10 * time.Minute
	cfg.AllowedContentTypes = []string{"image/png", "application/pdf", "audio/*"}

	if formatted := fmt.Sprintf("%+v", cfg); strings.Contains(formatted, "super-secret-storage-key") {
		t.Fatalf("SecretAccessKey leaked in fmt output: %s", formatted)
	}

	fixedNow := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	client, err := storage.New(cfg, storage.WithClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}

	badKeys := []string{
		"",
		"/leading/slash.png",
		"trailing/slash/",
		"double//slash.png",
		"tenants/../etc/passwd",
		"tenants/./file.png",
		`tenants\backslash.png`,
		"tenants/null\x00byte.png",
	}
	for _, badKey := range badKeys {
		_, putErr := client.PresignPut(t.Context(), storage.PresignPutInput{
			Key:           badKey,
			ContentType:   "image/png",
			ContentLength: 128,
		})
		assertAppErrCode(t, putErr, apperr.KindInvalidInput, storage.CodeInvalidKey)
		_ = apperrtest.RequireViolation(t, putErr, "key", "")
	}

	_, zeroLenErr := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           "tenants/t1/avatar.png",
		ContentType:   "image/png",
		ContentLength: 0,
	})
	assertAppErrCode(t, zeroLenErr, apperr.KindInvalidInput, storage.CodeInvalidContentLength)
	_ = apperrtest.RequireViolationWithParam(t, zeroLenErr, "content_length", apperr.ViolationMinValue, "min", "1")

	_, oversizeErr := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           "tenants/t1/avatar.png",
		ContentType:   "image/png",
		ContentLength: 1025,
	})
	assertAppErrCode(t, oversizeErr, apperr.KindInvalidInput, storage.CodeUploadTooLarge)
	_ = apperrtest.RequireViolationWithParam(t, oversizeErr, "content_length", apperr.ViolationMaxValue, "max", "1024")

	_, badCTErr := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           "tenants/t1/xss.html",
		ContentType:   "text/html; charset=utf-8",
		ContentLength: 256,
	})
	assertAppErrCode(t, badCTErr, apperr.KindInvalidInput, storage.CodeUnsupportedContentType)
	_ = apperrtest.RequireViolation(t, badCTErr, "content_type", apperr.ViolationNotAllowed)

	_, badTTLErr := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           "tenants/t1/avatar.png",
		ContentType:   "image/png",
		ContentLength: 256,
		TTL:           time.Hour,
	})
	assertAppErrCode(t, badTTLErr, apperr.KindInvalidInput, storage.CodeInvalidPresignTTL)
	_ = apperrtest.RequireViolation(t, badTTLErr, "ttl", apperr.ViolationOutOfRange)

	// The SigV4 canonical URI encodes spaces as %20; form encoding would invalidate the signature.
	putReq, err := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           "tenants/t1/voice note (1).ogg",
		ContentType:   "audio/ogg",
		ContentLength: 512,
	})
	if err != nil {
		t.Fatalf("valid PresignPut failed: %v", err)
	}
	if !strings.HasPrefix(putReq.URL, "https://files.example.com/tenant-assets/tenants/t1/voice%20note%20%281%29.ogg?") {
		t.Fatalf("unexpected PresignPut URL prefix: %s", putReq.URL)
	}
	parsedPut, err := url.Parse(putReq.URL)
	if err != nil {
		t.Fatalf("url.Parse(putReq.URL): %v", err)
	}
	if gotSH := parsedPut.Query().Get("X-Amz-SignedHeaders"); gotSH != "content-length;content-type;host" {
		t.Fatalf("X-Amz-SignedHeaders = %q, want content-length;content-type;host", gotSH)
	}
	if gotExp := parsedPut.Query().Get("X-Amz-Expires"); gotExp != "600" {
		t.Fatalf("default X-Amz-Expires = %q, want 600", gotExp)
	}
	if putReq.Headers.Get("Content-Type") != "audio/ogg" || putReq.Headers.Get("Content-Length") != "512" {
		t.Fatalf("unexpected required upload headers: %v", putReq.Headers)
	}
}

func TestHeadObjectDeleteObjectSigV4ServerVerificationAndOTel(t *testing.T) {
	t.Parallel()

	const (
		accessKey = "AKIA_LOCAL_TEST"
		secretKey = "s3_secret_signing_key_test_only"
		region    = "ap-northeast-1"
		bucket    = "blobs"
	)
	fixedNow := time.Date(2026, 11, 30, 12, 30, 45, 0, time.UTC)
	lastMod := time.Date(2026, 11, 29, 8, 15, 0, 0, time.UTC)

	objects := map[string]struct {
		contentType string
		size        int64
		etag        string
		data        []byte
	}{
		"tenants/tnt_01/secret-object-key-999.pdf": {
			contentType: "application/pdf",
			size:        4096,
			etag:        `"9b2cf535f27731c974343645a3985328"`,
			data:        bytes.Repeat([]byte("A"), 4096),
		},
	}

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyIncomingSigV4Header(r, accessKey, secretKey, region) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/blobs/tenants/tnt_01/trigger-503" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		prefix := "/" + bucket + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, prefix)

		switch r.Method {
		case http.MethodPut:
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			objects[key] = struct {
				contentType string
				size        int64
				etag        string
				data        []byte
			}{
				contentType: r.Header.Get("Content-Type"),
				size:        int64(len(body)),
				etag:        `"uploaded-etag"`,
				data:        body,
			}
			w.Header().Set("ETag", `"uploaded-etag"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			obj, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", obj.contentType)
			w.Header().Set("Content-Length", strconv.FormatInt(obj.size, 10))
			w.Header().Set("ETag", obj.etag)
			w.Header().Set("Last-Modified", lastMod.Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(obj.data)
		case http.MethodHead:
			obj, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", obj.contentType)
			w.Header().Set("Content-Length", strconv.FormatInt(obj.size, 10))
			w.Header().Set("ETag", obj.etag)
			w.Header().Set("Last-Modified", lastMod.Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if _, ok := objects[key]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	srv.Start()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(telemetry.NewAllowlistExporter(memExp)))
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
	})

	cfg := storage.DefaultConfig()
	cfg.Endpoint = srv.URL
	cfg.Region = region
	cfg.Bucket = bucket
	cfg.AccessKeyID = accessKey
	cfg.SecretAccessKey = config.NewSecret(secretKey)
	cfg.UsePathStyle = true

	client, err := storage.New(
		cfg,
		storage.WithClock(func() time.Time { return fixedNow }),
		storage.WithTracerProvider(tp),
		storage.WithMeterProvider(mp),
	)
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}

	const sensitiveKey = "tenants/tnt_01/secret-object-key-999.pdf"

	if _, presignErr := client.PresignPut(t.Context(), storage.PresignPutInput{
		Key:           sensitiveKey,
		ContentType:   "application/pdf",
		ContentLength: 4096,
	}); presignErr != nil {
		t.Fatalf("PresignPut failed: %v", presignErr)
	}
	if _, presignErr := client.PresignGet(t.Context(), sensitiveKey, 5*time.Minute); presignErr != nil {
		t.Fatalf("PresignGet failed: %v", presignErr)
	}

	info, err := client.HeadObject(t.Context(), sensitiveKey)
	if err != nil {
		t.Fatalf("HeadObject failed: %v", err)
	}
	if info.ContentLength != 4096 ||
		info.ContentType != "application/pdf" ||
		info.ETag != "9b2cf535f27731c974343645a3985328" ||
		!info.LastModified.Equal(lastMod) {
		t.Fatalf("unexpected ObjectInfo: %+v", info)
	}

	const putKey = "tenants/tnt_01/bridge-upload.png"
	putPayload := []byte("png-binary-payload")
	if putErr := client.PutObject(t.Context(), storage.PutObjectInput{
		Key:           putKey,
		ContentType:   "image/png",
		Body:          bytes.NewReader(putPayload),
		ContentLength: int64(len(putPayload)),
	}); putErr != nil {
		t.Fatalf("PutObject failed: %v", putErr)
	}
	getRC, getInfo, err := client.GetObject(t.Context(), putKey)
	if err != nil {
		t.Fatalf("GetObject failed: %v", err)
	}
	gotBytes, err := io.ReadAll(getRC)
	_ = getRC.Close()
	if err != nil {
		t.Fatalf("ReadAll GetObject body failed: %v", err)
	}
	if !bytes.Equal(gotBytes, putPayload) || getInfo.ContentType != "image/png" || getInfo.ContentLength != int64(len(putPayload)) {
		t.Fatalf("unexpected GetObject result: bytes=%q info=%+v", gotBytes, getInfo)
	}
	if err := client.DeleteObject(t.Context(), putKey); err != nil {
		t.Fatalf("DeleteObject(putKey) failed: %v", err)
	}
	if _, _, getMissingErr := client.GetObject(t.Context(), putKey); getMissingErr == nil {
		t.Fatal("expected GetObject on deleted object to fail")
	} else {
		assertAppErrCode(t, getMissingErr, apperr.KindNotFound, storage.CodeObjectNotFound)
	}

	if err := client.DeleteObject(t.Context(), sensitiveKey); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
	_, notFoundErr := client.HeadObject(t.Context(), sensitiveKey)
	assertAppErrCode(t, notFoundErr, apperr.KindNotFound, storage.CodeObjectNotFound)

	_, depErr := client.HeadObject(t.Context(), "tenants/tnt_01/trigger-503")
	assertAppErrCode(t, depErr, apperr.KindDependency, storage.CodeUpstreamFailed)
	if ae, ok := errors.AsType[*apperr.Error](depErr); !ok || !ae.Retryable {
		t.Fatalf("expected retryable apperr on 503, got %+v", depErr)
	}

	// Trace attribution must not expose object keys, credentials, or presigned signatures.
	spans := memExp.GetSpans()
	seenSpanNames := make(map[string]bool)
	var sawErrorSpan bool
	for _, sp := range spans {
		seenSpanNames[sp.Name] = true
		if sp.Status.Code == codes.Error {
			sawErrorSpan = true
		}
		var sawDriver bool
		for _, kv := range sp.Attributes {
			if kv.Key == attribute.Key("blob.driver") && kv.Value.AsString() == storage.DriverS3 {
				sawDriver = true
			}
			valStr := kv.Value.String()
			if strings.Contains(valStr, "secret-object-key-999") || strings.Contains(valStr, "X-Amz-Signature") || strings.Contains(valStr, secretKey) {
				t.Fatalf("span %q attribute %s leaked sensitive key/signature: %s", sp.Name, kv.Key, valStr)
			}
		}
		if !sawDriver {
			t.Fatalf("span %q missing blob.driver=s3 attribute: %v", sp.Name, sp.Attributes)
		}
	}
	for _, wantSpan := range []string{"blob.presign_put", "blob.presign_get", "blob.put", "blob.get", "blob.head", "blob.delete"} {
		if !seenSpanNames[wantSpan] {
			t.Errorf("missing expected OTel span %q in %v", wantSpan, seenSpanNames)
		}
	}
	if !sawErrorSpan {
		t.Fatal("expected error status on failed HeadObject spans")
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var sawDuration, sawOperations bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "blob.operation.duration":
				sawDuration = true
			case "blob.operations":
				sawOperations = true
				if m.Unit != "{operation}" {
					t.Fatalf("blob.operations Unit = %q, want {operation}", m.Unit)
				}
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok || len(sum.DataPoints) == 0 {
					t.Fatalf("expected non-empty Sum[int64] on blob.operations, got %T", m.Data)
				}
				for _, dp := range sum.DataPoints {
					if drv, exists := dp.Attributes.Value(attribute.Key("blob.driver")); !exists || drv.AsString() != storage.DriverS3 {
						t.Fatalf("expected blob.driver=s3 on metric, got %v", dp.Attributes)
					}
					if bkt, exists := dp.Attributes.Value(attribute.Key("blob.bucket")); !exists || bkt.AsString() != bucket {
						t.Fatalf("expected blob.bucket=%s on metric, got %v", bucket, dp.Attributes)
					}
					if out, exists := dp.Attributes.Value(attribute.Key("outcome")); !exists || (out.AsString() != "ok" && out.AsString() != "error") {
						t.Fatalf("expected outcome in {ok, error} on blob.operations, got %v", dp.Attributes)
					}
				}
			}
		}
	}
	if !sawDuration || !sawOperations {
		t.Fatalf("expected blob.operation.duration (%v) and blob.operations (%v) metrics", sawDuration, sawOperations)
	}
}

func assertAppErrCode(t *testing.T, err error, wantKind apperr.Kind, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s (%v), got nil", wantCode, wantKind)
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
	}
	if ae.Kind != wantKind || ae.Code != wantCode {
		t.Fatalf("apperr = (%v, %q), want (%v, %q)", ae.Kind, ae.Code, wantKind, wantCode)
	}
}

func verifyIncomingSigV4Header(r *http.Request, wantAccessKey, secretKey, wantRegion string) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}

	parts := make(map[string]string)
	for field := range strings.SplitSeq(strings.TrimPrefix(auth, prefix), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(field), "=")
		if ok {
			parts[k] = v
		}
	}

	amzDate := r.Header.Get("X-Amz-Date")
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if len(amzDate) < 8 || payloadHash == "" {
		return false
	}
	dateShort := amzDate[:8]
	wantScope := dateShort + "/" + wantRegion + "/s3/aws4_request"
	if parts["Credential"] != wantAccessKey+"/"+wantScope {
		return false
	}

	signedHeaderNames := strings.Split(parts["SignedHeaders"], ";")
	if !slices.Contains(signedHeaderNames, "host") ||
		!slices.Contains(signedHeaderNames, "x-amz-date") ||
		!slices.Contains(signedHeaderNames, "x-amz-content-sha256") {
		return false
	}

	var canonicalHdrs strings.Builder
	for _, h := range signedHeaderNames {
		val := strings.TrimSpace(r.Header.Get(h))
		if h == "host" {
			val = r.Host
		}
		canonicalHdrs.WriteString(h)
		canonicalHdrs.WriteByte(':')
		canonicalHdrs.WriteString(val)
		canonicalHdrs.WriteByte('\n')
	}

	uriPath := r.URL.EscapedPath()
	if uriPath == "" {
		uriPath = "/"
	}
	canonicalReq := strings.Join([]string{
		r.Method,
		uriPath,
		"",
		canonicalHdrs.String(),
		parts["SignedHeaders"],
		payloadHash,
	}, "\n")

	reqSum := sha256.Sum256([]byte(canonicalReq))
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		wantScope,
		hex.EncodeToString(reqSum[:]),
	}, "\n")

	macStep := func(key []byte, msg string) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write([]byte(msg))
		return m.Sum(nil)
	}
	kDate := macStep([]byte("AWS4"+secretKey), dateShort)
	kRegion := macStep(kDate, wantRegion)
	kService := macStep(kRegion, "s3")
	kSigning := macStep(kService, "aws4_request")
	wantSig := hex.EncodeToString(macStep(kSigning, strToSign))
	return hmac.Equal([]byte(parts["Signature"]), []byte(wantSig))
}

func TestNewOptionalUnconfiguredPartialAndValidConfig(t *testing.T) {
	t.Parallel()

	if (storage.Config{}).IsConfigured() || storage.DefaultConfig().IsConfigured() {
		t.Fatal("expected zero and default storage configs to report IsConfigured()=false")
	}
	if (storage.Config{Region: "auto"}).IsConfigured() {
		t.Fatal("expected default region 'auto' alone to report IsConfigured()=false")
	}
	if (storage.Config{SecretAccessKey: config.NewSecret("   ")}).IsConfigured() {
		t.Fatal("expected whitespace-only secret_access_key alone to report IsConfigured()=false")
	}

	for name, cfg := range map[string]storage.Config{
		"endpoint":              {Endpoint: "https://storage.example.com"},
		"public_endpoint":       {PublicEndpoint: "https://files.example.com"},
		"bucket":                {Bucket: "demo-bucket"},
		"access_key_id":         {AccessKeyID: "AKIAEXAMPLE"},
		"secret_key":            {SecretAccessKey: config.NewSecret("super-secret-key")},
		"use_path_style":        {UsePathStyle: true},
		"non_default_region":    {Region: "us-east-1"},
		"invalid_region":        {Region: "bad/region"},
		"control_char_region":   {Region: "\r\n"},
		"allowed_content_types": {AllowedContentTypes: []string{"image/png"}},
		"invalid_content_type":  {AllowedContentTypes: []string{"not-a-mime"}},
		"crlf_content_type":     {AllowedContentTypes: []string{"image/png; \r\nX-Evil: 1"}},
		"http_allow_tls12":      {HTTP: httpclient.Config{AllowTLS12: true}},
		"http_disable_redirect": {HTTP: httpclient.Config{DisableRedirects: true}},
	} {
		if !cfg.IsConfigured() {
			t.Fatalf("%s: expected IsConfigured()=true", name)
		}
		if _, err := storage.NewOptional(cfg); err == nil {
			t.Fatalf("%s: expected NewOptional to fail fast on partially configured storage", name)
		}
		if err := cfg.ValidateEnv(true); err == nil {
			t.Fatalf("%s: expected ValidateEnv(true) to fail fast on partially configured storage", name)
		}
		if err := cfg.ValidateEnvWithTransport(false, true); err == nil {
			t.Fatalf("%s: expected ValidateEnvWithTransport(false, true) to fail fast on partially configured storage", name)
		}
	}

	// Unconfigured storage still rejects invalid limit and HTTP transport values instead of skipping validation.
	for name, cfg := range map[string]storage.Config{
		"negative_max_upload_bytes": {MaxUploadBytes: -1},
		"negative_http_timeout":     {HTTP: httpclient.Config{Timeout: -5 * time.Second}},
		"default_ttl_too_short":     {DefaultPresignTTL: 500 * time.Millisecond},
		"default_ttl_exceeds_max":   {DefaultPresignTTL: 2 * time.Hour, MaxPresignTTL: time.Hour},
	} {
		if cfg.IsConfigured() {
			t.Fatalf("%s: expected unconfigured limit-only config to report IsConfigured()=false", name)
		}
		if err := cfg.ValidateEnv(true); err == nil {
			t.Fatalf("%s: expected ValidateEnv(true) to reject invalid unconfigured storage limits", name)
		}
		if err := cfg.ValidateEnvWithTransport(false, true); err == nil {
			t.Fatalf("%s: expected ValidateEnvWithTransport(false, true) to reject invalid unconfigured storage limits", name)
		}
		if _, err := storage.NewOptional(cfg); err == nil {
			t.Fatalf("%s: expected NewOptional to reject invalid unconfigured storage limits", name)
		}
	}

	cli, err := storage.NewOptional(storage.DefaultConfig())
	if err != nil || cli != nil {
		t.Fatalf("NewOptional(unconfigured default) = (%v, %v), want (nil, nil)", cli, err)
	}
	cli, err = storage.NewOptional(storage.Config{})
	if err != nil || cli != nil {
		t.Fatalf("NewOptional(zero config) = (%v, %v), want (nil, nil)", cli, err)
	}

	cfg := storage.Config{
		Endpoint:        "https://storage.example.com",
		Bucket:          "demo-bucket",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: config.NewSecret("super-secret-key"),
	}
	cli, err = storage.NewOptional(cfg)
	if err != nil || cli == nil {
		t.Fatalf("NewOptional(valid config with defaultable fields omitted) = (%v, %v), want non-nil client", cli, err)
	}

	whitespaceSecretCfg := cfg
	whitespaceSecretCfg.SecretAccessKey = config.NewSecret("   \t ")
	if err := whitespaceSecretCfg.Resolve().ValidateEnv(true); err == nil {
		t.Fatal("expected whitespace-only secret_access_key to fail ValidateEnv even in dev")
	}
	if _, err := storage.NewOptional(whitespaceSecretCfg); err == nil {
		t.Fatal("expected NewOptional to reject whitespace-only secret_access_key")
	}

	badCfg := storage.DefaultConfig()
	badCfg.Endpoint = "https://storage.example.com"
	if _, err := storage.NewOptional(badCfg); err == nil {
		t.Fatal("expected NewOptional with non-empty endpoint and missing credentials to fail validation")
	}

	// AllowsContentType supports empty allowlist, exact match, wildcard, and rejects invalid/mismatched MIME types.
	if !(storage.Config{}).AllowsContentType("application/zip") {
		t.Fatal("expected empty AllowedContentTypes to allow application/zip")
	}
	if !(storage.Config{AllowedContentTypes: []string{"application/zip"}}).AllowsContentType("APPLICATION/ZIP; charset=utf-8") {
		t.Fatal("expected normalized exact match for application/zip")
	}
	if !(storage.Config{AllowedContentTypes: []string{"application/*"}}).AllowsContentType("application/zip") {
		t.Fatal("expected wildcard application/* to allow application/zip")
	}
	if (storage.Config{AllowedContentTypes: []string{"image/png"}}).AllowsContentType("application/zip") {
		t.Fatal("expected image/png allowlist to reject application/zip")
	}
}

func TestConfigValidateEnv(t *testing.T) {
	t.Parallel()

	// Unconfigured optional storage passes both dev and non-dev ValidateEnv.
	if err := storage.DefaultConfig().ValidateEnv(false); err != nil {
		t.Fatalf("unconfigured DefaultConfig().ValidateEnv(false) failed: %v", err)
	}
	if err := storage.DefaultConfig().ValidateEnv(true); err != nil {
		t.Fatalf("unconfigured DefaultConfig().ValidateEnv(true) failed: %v", err)
	}

	validProd := func() storage.Config {
		cfg := storage.DefaultConfig()
		cfg.Endpoint = "https://r2.example.com"
		cfg.PublicEndpoint = "https://files.example.com"
		cfg.Bucket = "prod-assets"
		cfg.AccessKeyID = "AKIAPRODKEY123456789"
		cfg.SecretAccessKey = config.NewSecret("prod-real-secret-value-xyz987")
		return cfg
	}
	if err := validProd().ValidateEnv(false); err != nil {
		t.Fatalf("valid prod storage config failed ValidateEnv(false): %v", err)
	}

	devCfg := validProd()
	devCfg.Endpoint = "http://127.0.0.1:9000"
	devCfg.PublicEndpoint = "http://localhost:9000"
	devCfg.AccessKeyID = "memoh_dev_key"
	devCfg.SecretAccessKey = config.NewSecret("dev-secret-change-me")
	if err := devCfg.ValidateEnv(true); err != nil {
		t.Fatalf("dev storage config failed ValidateEnv(true): %v", err)
	}
	if err := devCfg.ValidateEnv(false); err == nil {
		t.Fatal("expected dev storage config to fail ValidateEnv(false)")
	}

	cases := []struct {
		name   string
		mutate func(*storage.Config)
	}{
		{name: "http_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "http://s3.internal:9000" }},
		{name: "loopback_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "https://127.0.0.1:9000" }},
		{name: "unspecified_ipv4_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "https://0.0.0.0:9000" }},
		{name: "unspecified_ipv6_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "https://[::]:9000" }},
		{name: "localhost_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "https://localhost:9000" }},
		{name: "ipv6_loopback_endpoint", mutate: func(c *storage.Config) { c.Endpoint = "https://[::1]:9000" }},
		{name: "http_public_endpoint", mutate: func(c *storage.Config) { c.PublicEndpoint = "http://files.example.com" }},
		{name: "localhost_public_endpoint", mutate: func(c *storage.Config) { c.PublicEndpoint = "https://localhost:9000" }},
		{name: "dev_prefix_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "dev-access-key" }},
		{name: "project_dev_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "memoh_dev_access" }},
		{name: "changeme_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "changeme" }},
		{name: "password_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "password" }},
		{name: "secret_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "secret" }},
		{name: "dummy_access_key", mutate: func(c *storage.Config) { c.AccessKeyID = "dummy" }},
		{name: "change_me_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("secret-change-me") }},
		{name: "placeholder_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("PLACEHOLDER_SECRET") }},
		{name: "changeme_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("changeme") }},
		{name: "password_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("password") }},
		{name: "secret_literal_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("secret") }},
		{name: "dummy_secret", mutate: func(c *storage.Config) { c.SecretAccessKey = config.NewSecret("dummy") }},
	}
	for _, tc := range cases {
		cfg := validProd()
		tc.mutate(&cfg)
		if err := cfg.ValidateEnv(false); err == nil {
			t.Fatalf("case %s: expected ValidateEnv(false) error, got nil", tc.name)
		}
	}
}

func TestConfigResolve(t *testing.T) {
	t.Parallel()

	def := storage.DefaultConfig()
	zeroResolved := (storage.Config{}).Resolve()
	if zeroResolved.Region != def.Region ||
		zeroResolved.DefaultPresignTTL != def.DefaultPresignTTL ||
		zeroResolved.MaxPresignTTL != def.MaxPresignTTL ||
		zeroResolved.MaxUploadBytes != def.MaxUploadBytes ||
		zeroResolved.HTTP != def.HTTP {
		t.Fatalf("zero Resolve() = %+v, want defaults %+v", zeroResolved, def)
	}
	if err := zeroResolved.ValidateEnv(false); err != nil {
		t.Fatalf("zero Resolve().ValidateEnv(false) failed: %v", err)
	}

	partial := storage.Config{
		Endpoint:            "https://r2.example.com",
		Bucket:              "prod-assets",
		AccessKeyID:         "AKIAPRODKEY123456789",
		SecretAccessKey:     config.NewSecret("prod-real-secret-value-xyz987"),
		AllowedContentTypes: []string{"image/png"},
		HTTP: httpclient.Config{
			Timeout:      30 * time.Second,
			MaxIdleConns: 5,
			AllowTLS12:   true,
		},
	}
	resolved := partial.Resolve()
	partial.AllowedContentTypes[0] = "text/plain"

	if err := resolved.ValidateEnv(false); err != nil {
		t.Fatalf("partial Resolve().ValidateEnv(false) failed: %v", err)
	}
	if resolved.Region != def.Region || resolved.DefaultPresignTTL != def.DefaultPresignTTL || resolved.MaxPresignTTL != def.MaxPresignTTL || resolved.MaxUploadBytes != def.MaxUploadBytes {
		t.Fatalf("partial Resolve() did not fill default scalar fields: %+v", resolved)
	}
	if resolved.HTTP.Timeout != 30*time.Second || !resolved.HTTP.AllowTLS12 || resolved.HTTP.DialTimeout != def.HTTP.DialTimeout || resolved.HTTP.MaxIdleConns != 5 || resolved.HTTP.MaxIdleConnsPerHost != 5 {
		t.Fatalf("partial Resolve().HTTP = %+v", resolved.HTTP)
	}
	if !slices.Equal(resolved.AllowedContentTypes, []string{"image/png"}) {
		t.Fatalf("partial Resolve().AllowedContentTypes was aliased or altered: %v", resolved.AllowedContentTypes)
	}

	// private_network allows plain HTTP container/LAN endpoints outside dev while still rejecting weak credentials.
	lanStorage := storage.DefaultConfig()
	lanStorage.Endpoint = "http://rustfs:9000"
	lanStorage.Bucket = "selfhost-assets"
	lanStorage.AccessKeyID = "AKIASELFHOST12345678"
	lanStorage.SecretAccessKey = config.NewSecret("strong-selfhost-storage-secret-key-9876")
	if err := lanStorage.ValidateEnvWithTransport(false, true); err != nil {
		t.Fatalf("ValidateEnvWithTransport(false, true) rejected valid LAN storage: %v", err)
	}
	if err := lanStorage.ValidateEnvWithTransport(false, false); err == nil {
		t.Fatal("expected strict TLS ValidateEnvWithTransport(false, false) to reject plain HTTP endpoint")
	}
	weakCredStorage := lanStorage
	weakCredStorage.SecretAccessKey = config.NewSecret("changeme")
	if err := weakCredStorage.ValidateEnvWithTransport(false, true); err == nil {
		t.Fatal("expected ValidateEnvWithTransport(false, true) to still reject weak credentials outside dev")
	}

	// Config.Resolve must not mask control characters in Region, and Validate must reject control chars in AllowedContentTypes.
	for _, badRegion := range []string{"\r\n", "\t", "us-east-1\n"} {
		badRegionCfg := lanStorage
		badRegionCfg.Region = badRegion
		if err := badRegionCfg.Resolve().Validate(); err == nil {
			t.Fatalf("Config region %q: expected Resolve().Validate() error", badRegion)
		}
		if _, err := storage.NewOptional(badRegionCfg); err == nil {
			t.Fatalf("Config region %q: expected NewOptional error", badRegion)
		}
	}
	badCTCfg := lanStorage
	badCTCfg.AllowedContentTypes = []string{"image/png; \r\nX-Evil: 1"}
	if err := badCTCfg.Validate(); err == nil {
		t.Fatal("expected Config.Validate() to reject control characters in AllowedContentTypes")
	}
}

func TestClientPutObjectMetadataHeadersAndValidation(t *testing.T) {
	t.Parallel()

	const (
		accessKey = "AKIA_META_TEST"
		secretKey = "s3_meta_signing_key_test_only"
		region    = "auto"
		bucket    = "avatars"
	)
	fixedNow := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)

	type capturedPut struct {
		signedHeaders      string
		contentType        string
		cacheControl       string
		contentDisposition string
		payloadHash        string
		body               []byte
	}
	var puts []capturedPut

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyIncomingSigV4Header(r, accessKey, secretKey, region) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		rawBody, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "AWS4-HMAC-SHA256 ")
		var signedHdrs string
		for field := range strings.SplitSeq(auth, ",") {
			if k, v, ok := strings.Cut(strings.TrimSpace(field), "="); ok && k == "SignedHeaders" {
				signedHdrs = v
			}
		}
		puts = append(puts, capturedPut{
			signedHeaders:      signedHdrs,
			contentType:        r.Header.Get("Content-Type"),
			cacheControl:       r.Header.Get("Cache-Control"),
			contentDisposition: r.Header.Get("Content-Disposition"),
			payloadHash:        r.Header.Get("X-Amz-Content-Sha256"),
			body:               rawBody,
		})
		w.WriteHeader(http.StatusOK)
	}))
	srv.Start()

	cfg := storage.DefaultConfig()
	cfg.Endpoint = srv.URL
	cfg.Region = region
	cfg.Bucket = bucket
	cfg.AccessKeyID = accessKey
	cfg.SecretAccessKey = config.NewSecret(secretKey)
	cfg.UsePathStyle = true
	cfg.MaxUploadBytes = 1024
	cfg.AllowedContentTypes = []string{"image/png"}

	client, err := storage.New(cfg, storage.WithClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("storage.New failed: %v", err)
	}

	// Verify compile-time compatibility with narrow storage.Store interface.
	var store storage.Store = client

	payload := []byte("png-bytes")
	if putErr := store.PutObject(t.Context(), storage.PutObjectInput{
		Key:                "users/u1/avatar.png",
		ContentType:        "image/png",
		Body:               bytes.NewReader(payload),
		ContentLength:      int64(len(payload)),
		CacheControl:       "public, max-age=31536000, immutable",
		ContentDisposition: "inline",
	}); putErr != nil {
		t.Fatalf("PutObject with metadata headers failed: %v", putErr)
	}

	if putErr := store.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/plain.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader(payload),
		ContentLength: int64(len(payload)),
	}); putErr != nil {
		t.Fatalf("PutObject without optional headers failed: %v", putErr)
	}

	if putErr := store.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/empty.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader(nil),
		ContentLength: 0,
	}); putErr != nil {
		t.Fatalf("PutObject with zero-byte payload failed: %v", putErr)
	}

	if len(puts) != 3 {
		t.Fatalf("expected 3 PUT requests, got %d", len(puts))
	}
	if puts[0].signedHeaders != "cache-control;content-disposition;content-type;host;x-amz-content-sha256;x-amz-date" {
		t.Fatalf("puts[0].signedHeaders = %q", puts[0].signedHeaders)
	}
	if puts[0].cacheControl != "public, max-age=31536000, immutable" || puts[0].contentDisposition != "inline" || !bytes.Equal(puts[0].body, payload) {
		t.Fatalf("unexpected puts[0]: %+v", puts[0])
	}
	if puts[1].signedHeaders != "content-type;host;x-amz-content-sha256;x-amz-date" {
		t.Fatalf("puts[1].signedHeaders = %q", puts[1].signedHeaders)
	}
	if puts[1].cacheControl != "" || puts[1].contentDisposition != "" {
		t.Fatalf("expected omitted optional headers on puts[1], got %+v", puts[1])
	}
	if len(puts[2].body) != 0 || puts[2].payloadHash != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("unexpected zero-byte put: %+v", puts[2])
	}

	// Control characters and invalid UTF-8 in optional headers must be rejected before issuing any HTTP request.
	badInputs := []struct {
		name      string
		in        storage.PutObjectInput
		wantCode  string
		wantField string
	}{
		{
			name: "cache_control_crlf",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          bytes.NewReader(payload),
				ContentLength: int64(len(payload)),
				CacheControl:  "public\r\nX-Evil: 1",
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "cache_control",
		},
		{
			name: "cache_control_lf",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          bytes.NewReader(payload),
				ContentLength: int64(len(payload)),
				CacheControl:  "public\nmax-age=60",
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "cache_control",
		},
		{
			name: "cache_control_nul",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          bytes.NewReader(payload),
				ContentLength: int64(len(payload)),
				CacheControl:  "public\x00",
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "cache_control",
		},
		{
			name: "content_disposition_crlf",
			in: storage.PutObjectInput{
				Key:                "users/u1/a.png",
				ContentType:        "image/png",
				Body:               bytes.NewReader(payload),
				ContentLength:      int64(len(payload)),
				ContentDisposition: "inline\r\nSet-Cookie: a=b",
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "content_disposition",
		},
		{
			name: "content_disposition_del",
			in: storage.PutObjectInput{
				Key:                "users/u1/a.png",
				ContentType:        "image/png",
				Body:               bytes.NewReader(payload),
				ContentLength:      int64(len(payload)),
				ContentDisposition: "inline\x7f",
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "content_disposition",
		},
		{
			name: "content_disposition_invalid_utf8",
			in: storage.PutObjectInput{
				Key:                "users/u1/a.png",
				ContentType:        "image/png",
				Body:               bytes.NewReader(payload),
				ContentLength:      int64(len(payload)),
				ContentDisposition: string([]byte{0xff, 0xfe}),
			},
			wantCode:  storage.CodeInvalidMetadata,
			wantField: "content_disposition",
		},
		{
			name: "zero_length_with_non_empty_body",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          bytes.NewReader(payload),
				ContentLength: 0,
			},
			wantCode:  storage.CodeInvalidContentLength,
			wantField: "content_length",
		},
		{
			name: "negative_length",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          bytes.NewReader(payload),
				ContentLength: -1,
			},
			wantCode:  storage.CodeInvalidContentLength,
			wantField: "content_length",
		},
		{
			name: "nil_body",
			in: storage.PutObjectInput{
				Key:           "users/u1/a.png",
				ContentType:   "image/png",
				Body:          nil,
				ContentLength: 10,
			},
			wantCode:  storage.CodeInvalidContentLength,
			wantField: "body",
		},
	}

	for _, tc := range badInputs {
		putErr := store.PutObject(t.Context(), tc.in)
		assertAppErrCode(t, putErr, apperr.KindInvalidInput, tc.wantCode)
		_ = apperrtest.RequireViolation(t, putErr, tc.wantField, "")
	}
	if len(puts) != 3 {
		t.Fatalf("invalid PutObject calls must not hit S3 server; got %d requests", len(puts))
	}
}
