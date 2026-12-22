package storage_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/storage"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func openTestLocalStore(t *testing.T, dir string, maxBytes int64, allowed []string, opts ...storage.Option) *storage.LocalStore {
	t.Helper()
	cfg := storage.DefaultStoreConfig()
	cfg.Driver = storage.DriverLocal
	cfg.Local.Dir = dir
	if maxBytes != 0 {
		cfg.MaxUploadBytes = maxBytes
	}
	cfg.AllowedContentTypes = allowed

	st, closeStore, err := storage.NewStore(cfg, opts...)
	if err != nil {
		t.Fatalf("storage.NewStore(local) failed: %v", err)
	}
	if closeStore == nil {
		t.Fatal("storage.NewStore(local) returned nil closer")
	}
	ls, ok := st.(*storage.LocalStore)
	if !ok {
		t.Fatalf("expected *storage.LocalStore, got %T", st)
	}
	t.Cleanup(func() { _ = closeStore() })
	return ls
}

func TestLocalStoreCRUDAtomicOverwriteAndParentDirPruning(t *testing.T) {
	t.Parallel()

	rootDir := filepath.Join(t.TempDir(), "nested-root", "avatars")
	ls := openTestLocalStore(t, rootDir, 1024, []string{"image/png", "application/octet-stream"})

	const key = "users/u1/avatar.png"
	payloadV1 := []byte("png-v1-bytes")
	if err := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:                key,
		ContentType:        "image/png",
		Body:               bytes.NewReader(payloadV1),
		ContentLength:      int64(len(payloadV1)),
		CacheControl:       "public, max-age=31536000, immutable",
		ContentDisposition: "inline",
	}); err != nil {
		t.Fatalf("PutObject(v1) failed: %v", err)
	}

	// Verify file exists with non-executable permissions and zero sidecar or temp files.
	diskPath := filepath.Join(rootDir, filepath.FromSlash(key))
	st, err := os.Stat(diskPath)
	if err != nil {
		t.Fatalf("os.Stat(%s): %v", diskPath, err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 != 0 {
		t.Fatalf("unexpected file mode %v", st.Mode())
	}
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)

	headInfo, err := ls.HeadObject(t.Context(), key)
	if err != nil {
		t.Fatalf("HeadObject failed: %v", err)
	}
	if headInfo.Key != key || headInfo.ContentLength != int64(len(payloadV1)) || headInfo.ContentType != "image/png" || headInfo.LastModified.IsZero() {
		t.Fatalf("unexpected HeadObject info: %+v", headInfo)
	}

	// Atomic overwrite replaces content cleanly without temp leftovers.
	payloadV2 := []byte("png-v2-longer-payload-bytes")
	if putErr := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           key,
		ContentType:   "image/png",
		Body:          bytes.NewReader(payloadV2),
		ContentLength: int64(len(payloadV2)),
	}); putErr != nil {
		t.Fatalf("PutObject(v2) failed: %v", putErr)
	}
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)

	rc, getInfo, err := ls.GetObject(t.Context(), key)
	if err != nil {
		t.Fatalf("GetObject failed: %v", err)
	}
	got, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	if !bytes.Equal(got, payloadV2) || getInfo.ContentLength != int64(len(payloadV2)) || getInfo.ContentType != "image/png" {
		t.Fatalf("unexpected GetObject: got=%q info=%+v", got, getInfo)
	}

	// Unknown extension falls back to application/octet-stream, and 0-byte objects are supported.
	const unknownKey = "blobs/zero.unknownext999"
	if putErr := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           unknownKey,
		ContentType:   "application/octet-stream",
		Body:          bytes.NewReader(nil),
		ContentLength: 0,
	}); putErr != nil {
		t.Fatalf("PutObject(0 bytes) failed: %v", putErr)
	}
	zeroInfo, err := ls.HeadObject(t.Context(), unknownKey)
	if err != nil {
		t.Fatalf("HeadObject(0 bytes) failed: %v", err)
	}
	if zeroInfo.ContentLength != 0 || zeroInfo.ContentType != "application/octet-stream" {
		t.Fatalf("unexpected zero-byte ObjectInfo: %+v", zeroInfo)
	}

	// Sibling preservation during parent directory pruning.
	const siblingKey = "users/u1/sibling.png"
	if putErr := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           siblingKey,
		ContentType:   "image/png",
		Body:          bytes.NewReader(payloadV1),
		ContentLength: int64(len(payloadV1)),
	}); putErr != nil {
		t.Fatalf("PutObject(sibling) failed: %v", putErr)
	}
	if delErr := ls.DeleteObject(t.Context(), key); delErr != nil {
		t.Fatalf("DeleteObject(key) failed: %v", delErr)
	}
	if _, statErr := os.Stat(filepath.Join(rootDir, "users", "u1", "sibling.png")); statErr != nil {
		t.Fatalf("sibling must remain intact after deleting first key: %v", statErr)
	}
	if delErr := ls.DeleteObject(t.Context(), siblingKey); delErr != nil {
		t.Fatalf("DeleteObject(siblingKey) failed: %v", delErr)
	}
	if _, statErr := os.Stat(filepath.Join(rootDir, "users")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected empty parent directory 'users' to be pruned, got statErr=%v", statErr)
	}
	// Root directory itself must remain present.
	if _, statErr := os.Stat(rootDir); statErr != nil {
		t.Fatalf("root directory must not be removed during pruning: %v", statErr)
	}

	// Missing object errors map to CodeObjectNotFound.
	_, err = ls.HeadObject(t.Context(), key)
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
	_, _, err = ls.GetObject(t.Context(), key)
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
	err = ls.DeleteObject(t.Context(), key)
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
}

func TestLocalStoreValidationStreamLengthAndCancellation(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	ls := openTestLocalStore(t, rootDir, 64, []string{"image/png"})

	for _, badKey := range []string{
		"",
		"/leading.png",
		"trailing/",
		"a//b.png",
		"../escape.png",
		"a/../b.png",
		"a/./b.png",
		`a\b.png`,
		"a/\x00.png",
		"a/\n.png",
	} {
		err := ls.PutObject(t.Context(), storage.PutObjectInput{
			Key:           badKey,
			ContentType:   "image/png",
			Body:          bytes.NewReader([]byte("x")),
			ContentLength: 1,
		})
		assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidKey)
		_, headErr := ls.HeadObject(t.Context(), badKey)
		assertAppErrCode(t, headErr, apperr.KindInvalidInput, storage.CodeInvalidKey)
		_, _, getErr := ls.GetObject(t.Context(), badKey)
		assertAppErrCode(t, getErr, apperr.KindInvalidInput, storage.CodeInvalidKey)
		delErr := ls.DeleteObject(t.Context(), badKey)
		assertAppErrCode(t, delErr, apperr.KindInvalidInput, storage.CodeInvalidKey)
	}

	// Disallowed MIME, oversized, negative length, nil body, and control chars in metadata.
	err := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/a.html",
		ContentType:   "text/html",
		Body:          bytes.NewReader([]byte("x")),
		ContentLength: 1,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeUnsupportedContentType)

	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/big.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader(bytes.Repeat([]byte("a"), 65)),
		ContentLength: 65,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeUploadTooLarge)

	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/neg.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader(nil),
		ContentLength: -1,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidContentLength)

	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/nil.png",
		ContentType:   "image/png",
		Body:          nil,
		ContentLength: 4,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidContentLength)

	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/hdr.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("abcd")),
		ContentLength: 4,
		CacheControl:  "public\r\nX-Inject: 1",
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidMetadata)
	_ = apperrtest.RequireViolation(t, err, "cache_control", apperr.ViolationInvalidCharacters)

	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:                "users/u1/hdr.png",
		ContentType:        "image/png",
		Body:               bytes.NewReader([]byte("abcd")),
		ContentLength:      4,
		ContentDisposition: "inline\n",
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidMetadata)
	_ = apperrtest.RequireViolation(t, err, "content_disposition", apperr.ViolationInvalidCharacters)

	// Short stream fails with mismatch and leaves no target or temp file.
	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/short.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("12345")),
		ContentLength: 10,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidContentLength)
	_ = apperrtest.RequireViolation(t, err, "content_length", apperr.ViolationMismatch)
	if _, statErr := os.Stat(filepath.Join(rootDir, "users", "u1", "short.png")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("short stream must not leave target file, statErr=%v", statErr)
	}
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)

	// Oversized stream fails with mismatch and leaves no target or temp file.
	err = ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/over.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("0123456789")),
		ContentLength: 5,
	})
	assertAppErrCode(t, err, apperr.KindInvalidInput, storage.CodeInvalidContentLength)
	_ = apperrtest.RequireViolation(t, err, "content_length", apperr.ViolationMismatch)
	if _, statErr := os.Stat(filepath.Join(rootDir, "users", "u1", "over.png")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("oversized stream must not leave target file, statErr=%v", statErr)
	}
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)

	// Pre-canceled context aborts cleanly without leaving temp files.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	err = ls.PutObject(canceledCtx, storage.PutObjectInput{
		Key:           "users/u1/canceled.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("abcd")),
		ContentLength: 4,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on canceled PutObject, got %v", err)
	}
	assertAppErrCode(t, err, apperr.KindCanceled, apperr.CodeRPCCanceled)
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)
}

func TestLocalStoreRejectsSymlinksDirsAndFIFOs(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("outside-secret-data"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	ls := openTestLocalStore(t, rootDir, 1024, nil)
	if err := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/real.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("real-png")),
		ContentLength: 8,
	}); err != nil {
		t.Fatalf("PutObject(real.png): %v", err)
	}

	// 1. Directory keys behave as non-existent objects and are never deleted.
	_, err := ls.HeadObject(t.Context(), "users/u1")
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
	_, _, err = ls.GetObject(t.Context(), "users/u1")
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
	err = ls.DeleteObject(t.Context(), "users/u1")
	assertAppErrCode(t, err, apperr.KindNotFound, storage.CodeObjectNotFound)
	if _, statErr := os.Stat(filepath.Join(rootDir, "users", "u1", "real.png")); statErr != nil {
		t.Fatalf("DeleteObject on directory key must not remove directory contents: %v", statErr)
	}

	// 2. Internal symlink and outside-escaping symlink must be rejected.
	internalLink := filepath.Join(rootDir, "users", "u1", "internal-link.png")
	if symErr := os.Symlink("real.png", internalLink); symErr != nil {
		t.Fatalf("create internal symlink: %v", symErr)
	}
	escapeLink := filepath.Join(rootDir, "users", "u1", "escape-link.png")
	if symErr := os.Symlink(outsideSecret, escapeLink); symErr != nil {
		t.Fatalf("create escape symlink: %v", symErr)
	}
	for _, linkKey := range []string{"users/u1/internal-link.png", "users/u1/escape-link.png"} {
		_, err = ls.HeadObject(t.Context(), linkKey)
		assertAppErrCode(t, err, apperr.KindPermissionDenied, storage.CodeAccessDenied)
		_, _, err = ls.GetObject(t.Context(), linkKey)
		assertAppErrCode(t, err, apperr.KindPermissionDenied, storage.CodeAccessDenied)
		err = ls.DeleteObject(t.Context(), linkKey)
		assertAppErrCode(t, err, apperr.KindPermissionDenied, storage.CodeAccessDenied)
	}

	// 3. Directory symlink escaping root must block traversal for Put, Head, and Get.
	escapeDirLink := filepath.Join(rootDir, "users", "escape-dir")
	if symErr := os.Symlink(outsideDir, escapeDirLink); symErr != nil {
		t.Fatalf("create escape dir symlink: %v", symErr)
	}
	if putErr := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/escape-dir/pwn.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("bad")),
		ContentLength: 3,
	}); putErr == nil {
		t.Fatal("expected PutObject through escaping directory symlink to fail")
	} else if strings.Contains(putErr.Error(), outsideDir) || strings.Contains(putErr.Error(), rootDir) {
		t.Fatalf("error leaked filesystem path: %v", putErr)
	}
	if _, statErr := os.Stat(filepath.Join(outsideDir, "pwn.png")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("PutObject escaped root directory: statErr=%v", statErr)
	}
	if _, headErr := ls.HeadObject(t.Context(), "users/escape-dir/secret.txt"); headErr == nil {
		t.Fatal("expected HeadObject through escaping directory symlink to fail")
	}
	if _, _, getErr := ls.GetObject(t.Context(), "users/escape-dir/secret.txt"); getErr == nil {
		t.Fatal("expected GetObject through escaping directory symlink to fail")
	}

	// 4. FIFO named pipe must be rejected via Lstat without blocking on Open.
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(rootDir, "users", "u1", "pipe.png")
		if mkErr := syscall.Mkfifo(fifoPath, 0o640); mkErr != nil {
			t.Fatalf("mkfifo: %v", mkErr)
		}
		_, err = ls.HeadObject(t.Context(), "users/u1/pipe.png")
		assertAppErrCode(t, err, apperr.KindPermissionDenied, storage.CodeAccessDenied)
		_, _, err = ls.GetObject(t.Context(), "users/u1/pipe.png")
		assertAppErrCode(t, err, apperr.KindPermissionDenied, storage.CodeAccessDenied)

		// 5. Permission-denied OS error maps cleanly to CodeAccessDenied without leaking path.
		if os.Geteuid() != 0 {
			lockedPath := filepath.Join(rootDir, "users", "u1", "locked.png")
			if wErr := os.WriteFile(lockedPath, []byte("secret"), 0o600); wErr != nil {
				t.Fatalf("write locked file: %v", wErr)
			}
			if chErr := os.Chmod(lockedPath, 0o000); chErr != nil {
				t.Fatalf("chmod locked file: %v", chErr)
			}
			t.Cleanup(func() { _ = os.Chmod(lockedPath, 0o600) })

			_, _, permErr := ls.GetObject(t.Context(), "users/u1/locked.png")
			assertAppErrCode(t, permErr, apperr.KindPermissionDenied, storage.CodeAccessDenied)
			if strings.Contains(permErr.Error(), rootDir) {
				t.Fatalf("permission error leaked rootDir: %v", permErr)
			}
		}
	}
}

func TestLocalStoreConcurrentPutDeleteParentPruneRace(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	ls := openTestLocalStore(t, rootDir, 4096, []string{"image/png"})

	const (
		workers    = 8
		iterations = 25
	)
	errCh := make(chan error, workers*iterations*2)
	var wg sync.WaitGroup

	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				key := fmt.Sprintf("shared/nested/dir/w%d-%d.png", w, i)
				payload := fmt.Appendf(nil, "avatar-%d-%d", w, i)
				if err := ls.PutObject(t.Context(), storage.PutObjectInput{
					Key:           key,
					ContentType:   "image/png",
					Body:          bytes.NewReader(payload),
					ContentLength: int64(len(payload)),
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d PutObject: %w", w, i, err)
					return
				}
				if err := ls.DeleteObject(t.Context(), key); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d DeleteObject: %w", w, i, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	assertNoLeftoverTmpOrSidecarFiles(t, rootDir)
	if _, statErr := os.Stat(filepath.Join(rootDir, "shared")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected shared parent directories to be pruned after all deletes, statErr=%v", statErr)
	}
}

func TestLocalStoreCloseOTelAndNoPathLeak(t *testing.T) {
	t.Parallel()

	rootDir := filepath.Join(t.TempDir(), "secret-storage-root-9911")
	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(telemetry.NewAllowlistExporter(memExp)))
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
	})

	ls := openTestLocalStore(
		t,
		rootDir,
		1024,
		[]string{"image/png"},
		storage.WithTracerProvider(tp),
		storage.WithMeterProvider(mp),
	)

	const sensitiveKey = "users/secret-user-7733/private-avatar-4422.png"
	payload := []byte("otel-png-data")
	if err := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           sensitiveKey,
		ContentType:   "image/png",
		Body:          bytes.NewReader(payload),
		ContentLength: int64(len(payload)),
	}); err != nil {
		t.Fatalf("PutObject failed: %v", err)
	}
	if _, err := ls.HeadObject(t.Context(), sensitiveKey); err != nil {
		t.Fatalf("HeadObject failed: %v", err)
	}
	rc, _, err := ls.GetObject(t.Context(), sensitiveKey)
	if err != nil {
		t.Fatalf("GetObject failed: %v", err)
	}
	_ = rc.Close()
	if err := ls.DeleteObject(t.Context(), sensitiveKey); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}

	// Trigger NotFound error and post-Close error to verify error mapping and zero path leakage.
	_, notFoundErr := ls.HeadObject(t.Context(), sensitiveKey)
	assertAppErrCode(t, notFoundErr, apperr.KindNotFound, storage.CodeObjectNotFound)
	assertNoSensitiveLeak(t, notFoundErr.Error(), rootDir, sensitiveKey)

	if err := ls.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := ls.Close(); err != nil {
		t.Fatalf("second idempotent Close failed: %v", err)
	}

	closedPutErr := ls.PutObject(t.Context(), storage.PutObjectInput{
		Key:           sensitiveKey,
		ContentType:   "image/png",
		Body:          bytes.NewReader(payload),
		ContentLength: int64(len(payload)),
	})
	assertAppErrCode(t, closedPutErr, apperr.KindDependency, storage.CodeUpstreamFailed)
	if ae, ok := errors.AsType[*apperr.Error](closedPutErr); !ok || !ae.Retryable {
		t.Fatalf("expected retryable apperr after Close, got %+v", closedPutErr)
	}
	assertNoSensitiveLeak(t, closedPutErr.Error(), rootDir, sensitiveKey)

	spans := memExp.GetSpans()
	seenSpans := make(map[string]bool)
	var sawErrorSpan bool
	for _, sp := range spans {
		seenSpans[sp.Name] = true
		if sp.Status.Code == codes.Error {
			sawErrorSpan = true
		}
		var sawDriver bool
		for _, kv := range sp.Attributes {
			if kv.Key == attribute.Key("blob.driver") && kv.Value.AsString() == storage.DriverLocal {
				sawDriver = true
			}
			assertNoSensitiveLeak(t, kv.Value.String(), rootDir, sensitiveKey)
		}
		if !sawDriver {
			t.Fatalf("span %q missing blob.driver=local attribute: %v", sp.Name, sp.Attributes)
		}
		for _, ev := range sp.Events {
			for _, kv := range ev.Attributes {
				assertNoSensitiveLeak(t, kv.Value.String(), rootDir, sensitiveKey)
			}
		}
	}
	for _, wantSpan := range []string{"blob.put", "blob.get", "blob.head", "blob.delete"} {
		if !seenSpans[wantSpan] {
			t.Errorf("missing expected OTel span %q in %v", wantSpan, seenSpans)
		}
	}
	if !sawErrorSpan {
		t.Fatal("expected error status on failed LocalStore spans")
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
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok || len(sum.DataPoints) == 0 {
					t.Fatalf("expected non-empty Sum[int64] on blob.operations, got %T", m.Data)
				}
				for _, dp := range sum.DataPoints {
					if drv, exists := dp.Attributes.Value(attribute.Key("blob.driver")); !exists || drv.AsString() != storage.DriverLocal {
						t.Fatalf("expected blob.driver=local on metric, got %v", dp.Attributes)
					}
					if out, exists := dp.Attributes.Value(attribute.Key("outcome")); !exists || (out.AsString() != "ok" && out.AsString() != "error") {
						t.Fatalf("expected outcome in {ok, error}, got %v", dp.Attributes)
					}
					for _, kv := range dp.Attributes.ToSlice() {
						assertNoSensitiveLeak(t, kv.Value.String(), rootDir, sensitiveKey)
					}
				}
			}
		}
	}
	if !sawDuration || !sawOperations {
		t.Fatalf("expected blob.operation.duration (%v) and blob.operations (%v) metrics", sawDuration, sawOperations)
	}
}

func assertNoLeftoverTmpOrSidecarFiles(t *testing.T, rootDir string) {
	t.Helper()
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") || strings.HasSuffix(name, ".attrs") {
			t.Errorf("unexpected leftover temp or sidecar file: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk rootDir: %v", err)
	}
}

func assertNoSensitiveLeak(t *testing.T, text string, forbidden ...string) {
	t.Helper()
	for _, token := range append([]string{"secret-storage-root-9911", "secret-user-7733", "private-avatar-4422"}, forbidden...) {
		if strings.Contains(text, token) {
			t.Fatalf("output leaked sensitive path or key %q: %s", token, text)
		}
	}
}
