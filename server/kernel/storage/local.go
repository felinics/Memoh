package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"os"
	"path"
	"strings"
	"sync"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	localDirPerm            fs.FileMode = 0o750
	localFilePerm           fs.FileMode = 0o640
	defaultLocalContentType             = "application/octet-stream"
	localTempFilePrefix                 = ".tmp-"
	localTempCreateAttempts             = 4
)

var (
	_ Store     = (*LocalStore)(nil)
	_ io.Closer = (*LocalStore)(nil)
)

// LocalStore stores objects as regular files confined beneath a single directory via os.Root,
// using atomic same-directory temp-file renames and OpenTelemetry tracing and metrics.
type LocalStore struct {
	root                *os.Root
	maxUploadBytes      int64
	allowedContentTypes []string
	tracer              trace.Tracer
	durationHist        metric.Float64Histogram
	opCounter           metric.Int64Counter
	dirMu               sync.RWMutex
	closeOnce           sync.Once
	closeErr            error
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr contextReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

func newLocalStore(cfg StoreConfig, opts ...Option) (*LocalStore, error) {
	dir := strings.TrimSpace(cfg.Local.Dir)
	if err := os.MkdirAll(dir, localDirPerm); err != nil {
		return nil, fmt.Errorf("storage: create local root directory: %w", sanitizeOSError(err))
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("storage: open local root directory: %w", sanitizeOSError(err))
	}

	cOpts := applyClientOptions(opts)
	durHist, opCnt, err := newBlobMetrics(cOpts.meterProvider)
	if err != nil {
		_ = root.Close()
		return nil, err
	}

	return &LocalStore{
		root:                root,
		maxUploadBytes:      cfg.MaxUploadBytes,
		allowedContentTypes: normalizeAllowedContentTypes(cfg.AllowedContentTypes),
		tracer:              cOpts.tracerProvider.Tracer(storageScopeName),
		durationHist:        durHist,
		opCounter:           opCnt,
	}, nil
}

// PutObject validates metadata, writes in.Body to a same-directory temporary file inside the root,
// enforces exact in.ContentLength bytes, fsyncs, and atomically renames the file to in.Key.
func (s *LocalStore) PutObject(ctx context.Context, in PutObjectInput) error {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := s.tracer.Start(ctx, spanPut, s.spanOptions(opPut)...)
	defer span.End()

	err := s.putObject(ctx, in)
	s.recordOperation(ctx, span, start, opPut, err)
	return err
}

// GetObject opens key as a regular file inside the root and returns its reader and inferred metadata.
// Callers are responsible for closing the returned io.ReadCloser when err == nil.
func (s *LocalStore) GetObject(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := s.tracer.Start(ctx, spanGet, s.spanOptions(opGet)...)
	defer span.End()

	body, info, err := s.getObject(ctx, key)
	s.recordOperation(ctx, span, start, opGet, err)
	return body, info, err
}

// HeadObject inspects key via Lstat inside the root and returns metadata for regular files only.
func (s *LocalStore) HeadObject(ctx context.Context, key string) (ObjectInfo, error) {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := s.tracer.Start(ctx, spanHead, s.spanOptions(opHead)...)
	defer span.End()

	info, err := s.headObject(ctx, key)
	s.recordOperation(ctx, span, start, opHead, err)
	return info, err
}

// DeleteObject removes key from the root and iteratively prunes any empty parent directories beneath root.
func (s *LocalStore) DeleteObject(ctx context.Context, key string) error {
	ctx = nonNilContext(ctx)
	start := time.Now()
	ctx, span := s.tracer.Start(ctx, spanDelete, s.spanOptions(opDelete)...)
	defer span.End()

	err := s.deleteObject(ctx, key)
	s.recordOperation(ctx, span, start, opDelete, err)
	return err
}

// Close releases the underlying os.Root directory handle. Subsequent calls are safe and return the first close result.
func (s *LocalStore) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.root.Close()
	})
	return s.closeErr
}

func (s *LocalStore) putObject(ctx context.Context, in PutObjectInput) error {
	if _, err := validatePutObjectInput(in, s.maxUploadBytes, s.allowedContentTypes); err != nil {
		return err
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return ctxErr
	}

	dir := path.Dir(in.Key)
	f, tmpRel, err := s.createTempObjectFile(dir)
	if err != nil {
		return mapLocalPutError(err)
	}

	committed := false
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if !committed {
			_ = s.root.Remove(tmpRel)
			s.pruneEmptyParentDirs(dir)
		}
	}()

	if err := writeTempObjectFile(ctx, f, in.Body, in.ContentLength); err != nil {
		return err
	}

	closeErr := f.Close()
	f = nil
	if closeErr != nil {
		return mapLocalPutError(closeErr)
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return ctxErr
	}
	if err := s.root.Rename(tmpRel, in.Key); err != nil {
		return mapLocalPutError(err)
	}
	committed = true
	return nil
}

func (s *LocalStore) createTempObjectFile(dir string) (*os.File, string, error) {
	s.dirMu.RLock()
	defer s.dirMu.RUnlock()

	var lastErr error
	for attempt := range localTempCreateAttempts {
		if dir != "." {
			if err := s.root.MkdirAll(dir, localDirPerm); err != nil {
				lastErr = err
				if attempt+1 < localTempCreateAttempts && errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, "", err
			}
		}

		tmpRel := path.Join(dir, localTempFilePrefix+uuid.NewV7().String())
		f, err := s.root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, localFilePerm)
		if err == nil {
			return f, tmpRel, nil
		}
		lastErr = err
		if dir != "." && attempt+1 < localTempCreateAttempts && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return nil, "", err
	}
	return nil, "", lastErr
}

func (s *LocalStore) getObject(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := validateObjectKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return nil, ObjectInfo{}, ctxErr
	}

	lstatInfo, err := s.root.Lstat(key)
	if err != nil {
		return nil, ObjectInfo{}, mapLocalError(opGet, err)
	}
	if err = validateRegularFileInfo(lstatInfo); err != nil {
		return nil, ObjectInfo{}, err
	}

	f, err := s.root.Open(key)
	if err != nil {
		return nil, ObjectInfo{}, mapLocalError(opGet, err)
	}
	statInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, ObjectInfo{}, mapLocalError(opGet, err)
	}
	if err = validateRegularFileInfo(statInfo); err != nil {
		_ = f.Close()
		return nil, ObjectInfo{}, err
	}
	return f, buildLocalObjectInfo(key, statInfo), nil
}

func (s *LocalStore) headObject(ctx context.Context, key string) (ObjectInfo, error) {
	if err := validateObjectKey(key); err != nil {
		return ObjectInfo{}, err
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return ObjectInfo{}, ctxErr
	}

	info, err := s.root.Lstat(key)
	if err != nil {
		return ObjectInfo{}, mapLocalError(opHead, err)
	}
	if err = validateRegularFileInfo(info); err != nil {
		return ObjectInfo{}, err
	}
	return buildLocalObjectInfo(key, info), nil
}

func (s *LocalStore) deleteObject(ctx context.Context, key string) error {
	if err := validateObjectKey(key); err != nil {
		return err
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return ctxErr
	}

	info, err := s.root.Lstat(key)
	if err != nil {
		return mapLocalError(opDelete, err)
	}
	if err = validateRegularFileInfo(info); err != nil {
		return err
	}
	if err = s.root.Remove(key); err != nil {
		return mapLocalError(opDelete, err)
	}
	s.pruneEmptyParentDirs(path.Dir(key))
	return nil
}

func (s *LocalStore) pruneEmptyParentDirs(dir string) {
	s.dirMu.Lock()
	defer s.dirMu.Unlock()

	for dir != "" && dir != "." && dir != "/" {
		if err := s.root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

func (s *LocalStore) spanOptions(opName string) []trace.SpanStartOption {
	return []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String(attrBlobOperation, opName),
			attribute.String(attrBlobDriver, DriverLocal),
		),
	}
}

func (s *LocalStore) recordOperation(ctx context.Context, span trace.Span, start time.Time, opName string, opErr error) {
	durSeconds := time.Since(start).Seconds()
	outcomeVal := outcomeOK
	if opErr != nil {
		outcomeVal = outcomeError
		span.RecordError(sanitizeSpanError(opErr))
		span.SetStatus(codes.Error, "blob_operation_failed")
	}

	metricOpt := metric.WithAttributes(
		attribute.String(attrBlobOperation, opName),
		attribute.String(attrBlobDriver, DriverLocal),
		attribute.String(attrOutcome, outcomeVal),
	)
	if s.durationHist != nil {
		s.durationHist.Record(ctx, durSeconds, metricOpt)
	}
	if s.opCounter != nil {
		s.opCounter.Add(ctx, 1, metricOpt)
	}
}

func writeTempObjectFile(ctx context.Context, f *os.File, body io.Reader, expectedLen int64) error {
	limit := expectedLen
	if limit < math.MaxInt64 {
		limit++
	}
	written, copyErr := io.Copy(f, io.LimitReader(contextReader{ctx: ctx, r: body}, limit))
	if copyErr != nil {
		if ctxErr := mapContextError(copyErr); ctxErr != nil {
			return ctxErr
		}
		return mapLocalPutError(copyErr)
	}
	if ctxErr := mapContextError(ctx.Err()); ctxErr != nil {
		return ctxErr
	}
	if written != expectedLen {
		return apperr.FieldError(
			CodeInvalidContentLength,
			"object body length does not match declared content_length",
			"content_length",
			apperr.ViolationMismatch,
			"body length must match content_length",
		)
	}
	if err := f.Sync(); err != nil {
		return mapLocalPutError(err)
	}
	return nil
}

func validateRegularFileInfo(info fs.FileInfo) error {
	if info.IsDir() {
		return apperr.New(apperr.KindNotFound, CodeObjectNotFound, "object not found")
	}
	if !info.Mode().IsRegular() {
		return apperr.New(apperr.KindPermissionDenied, CodeAccessDenied, "object storage access denied")
	}
	return nil
}

func buildLocalObjectInfo(key string, info fs.FileInfo) ObjectInfo {
	return ObjectInfo{
		Key:           key,
		ContentLength: info.Size(),
		ContentType:   localContentType(key),
		LastModified:  info.ModTime().UTC(),
	}
}

func localContentType(key string) string {
	if ext := path.Ext(key); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return defaultLocalContentType
}

func mapContextError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return apperr.Wrap(err, apperr.KindCanceled, apperr.CodeRPCCanceled, "object storage operation canceled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apperr.Wrap(err, apperr.KindTimeout, apperr.CodeRPCDeadlineExceeded, "object storage operation timed out")
	}
	return nil
}

func mapLocalError(op string, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := mapContextError(err); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, fs.ErrNotExist) {
		return apperr.New(apperr.KindNotFound, CodeObjectNotFound, "object not found")
	}
	if errors.Is(err, fs.ErrPermission) {
		return apperr.New(apperr.KindPermissionDenied, CodeAccessDenied, "object storage access denied")
	}
	return apperr.Wrap(sanitizeOSError(err), apperr.KindDependency, CodeUpstreamFailed, fmt.Sprintf("object storage %s failed", op)).WithRetryable(true)
}

func mapLocalPutError(err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := mapContextError(err); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, fs.ErrPermission) {
		return apperr.New(apperr.KindPermissionDenied, CodeAccessDenied, "object storage access denied")
	}
	return apperr.Wrap(sanitizeOSError(err), apperr.KindDependency, CodeUpstreamFailed, "object storage put failed").WithRetryable(true)
}

func sanitizeOSError(err error) error {
	if err == nil {
		return nil
	}
	if pe, ok := errors.AsType[*os.PathError](err); ok && pe.Err != nil {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	if le, ok := errors.AsType[*os.LinkError](err); ok && le.Err != nil {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	if se, ok := errors.AsType[*os.SyscallError](err); ok && se.Err != nil {
		return fmt.Errorf("%s: %w", se.Syscall, se.Err)
	}
	return err
}
