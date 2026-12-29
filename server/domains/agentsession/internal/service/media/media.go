// Package media validates, transforms, and stores tenant-scoped chat attachments and read_media images.
package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // Register GIF decoder.
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"mime"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"
	"uuid"

	_ "github.com/akazwz/webp" // Register WebP decoder.
	xdraw "golang.org/x/image/draw"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

const (
	// KindImage classifies image attachments and read_media visual outputs.
	KindImage = "image"
	// KindFile classifies non-image file attachments (PDF and UTF-8 text documents).
	KindFile = "file"

	// DetailHigh resizes large images to fit PromptImageMaxDimension while preserving aspect ratio.
	DetailHigh = "high"
	// DetailOriginal preserves source image dimensions without downscaling.
	DetailOriginal = "original"

	// ScopeChat namespaces customer-uploaded chat composer attachments.
	ScopeChat = "chat"
	// ScopeMedia namespaces tool-produced visual media such as read_media outputs.
	ScopeMedia = "media"

	// MaxUploadBytes bounds one uploaded attachment payload (4 MiB).
	MaxUploadBytes = 4 << 20
	// MaxInlineDataURLBytes bounds inline data URL payloads when object storage is not configured (2 MiB).
	MaxInlineDataURLBytes = 2 << 20
	// MaxAttachmentsPerMessage caps attachments submitted on a single user message.
	MaxAttachmentsPerMessage = 8
	// MaxFilenameBytes bounds sanitized attachment display filenames.
	MaxFilenameBytes = 128

	// MaxImageDimension bounds input image width or height before full decode.
	MaxImageDimension = 8192
	// MaxImagePixels bounds input image pixel count before full decode.
	MaxImagePixels = 32_000_000
	// MaxDecodedBytes bounds estimated decoded raster memory (64 MiB).
	MaxDecodedBytes int64 = 64 << 20
	// PromptImageMaxDimension matches Kodex high-detail downscale target.
	PromptImageMaxDimension = 2048

	jpegQuality = 90

	defaultAttachmentName = "attachment"
	mimePNG               = "image/png"
	mimeJPEG              = "image/jpeg"
	mimeGIF               = "image/gif"
	mimeWebP              = "image/webp"
	mimePDF               = "application/pdf"
	mimeTextPlain         = "text/plain"
	mimeTextMarkdown      = "text/markdown"
	mimeTextCSV           = "text/csv"
	mimeJSON              = "application/json"
)

// ProcessedImage describes a validated and optionally resized raster image ready for model input.
type ProcessedImage struct {
	Data      []byte
	MIMEType  string
	Width     int
	Height    int
	Detail    string
	SizeBytes int64
}

// ValidatedAttachment describes a validated image or file payload.
type ValidatedAttachment struct {
	Kind      string
	MIMEType  string
	Name      string
	Data      []byte
	SizeBytes int64
	Width     int
	Height    int
}

// Store provides tenant-isolated object storage operations for chat attachments and read_media outputs.
type Store struct {
	storage storage.Store
}

// NewStore wraps an optional object storage backend. A nil backend returns nil.
func NewStore(st storage.Store) *Store {
	if st == nil {
		return nil
	}
	return &Store{storage: st}
}

// Put validates scope and stores data under a canonical tenant-scoped key.
func (s *Store) Put(ctx context.Context, tenantID uuid.UUID, scope, mimeType string, data []byte) (string, error) {
	if s == nil || s.storage == nil {
		return "", apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "media storage is not configured")
	}
	key, err := NewStorageKey(tenantID, scope, mimeType)
	if err != nil {
		return "", err
	}
	if err := s.storage.PutObject(ctx, storage.PutObjectInput{
		Key:                key,
		ContentType:        mimeType,
		Body:               bytes.NewReader(data),
		ContentLength:      int64(len(data)),
		CacheControl:       "private, max-age=31536000, immutable",
		ContentDisposition: defaultAttachmentName,
	}); err != nil {
		return "", apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "failed to store media object").WithRetryable(true)
	}
	return key, nil
}

// Head checks existence and byte length of a tenant-owned storage key.
func (s *Store) Head(ctx context.Context, tenantID uuid.UUID, key string) (int64, string, error) {
	if s == nil || s.storage == nil {
		return 0, "", apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "media storage is not configured")
	}
	_, _, mimeType, err := ValidateTenantKey(tenantID, key)
	if err != nil {
		return 0, "", err
	}
	info, err := s.storage.HeadObject(ctx, key)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == storage.CodeObjectNotFound {
			return 0, "", apperr.New(apperr.KindNotFound, public.CodeInvalidInput, "attachment not found")
		}
		return 0, "", apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "failed to inspect media object").WithRetryable(true)
	}
	if info.ContentLength <= 0 || info.ContentLength > MaxUploadBytes {
		return 0, "", apperr.FieldError(public.CodeInvalidInput, "attachment size out of bounds", "storage_key", apperr.ViolationOutOfRange, "attachment size is out of bounds")
	}
	return info.ContentLength, mimeType, nil
}

// Get downloads a tenant-owned media object bounded by MaxUploadBytes.
func (s *Store) Get(ctx context.Context, tenantID uuid.UUID, key string) ([]byte, string, error) {
	if s == nil || s.storage == nil {
		return nil, "", apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "media storage is not configured")
	}
	_, _, mimeType, err := ValidateTenantKey(tenantID, key)
	if err != nil {
		return nil, "", err
	}
	body, info, err := s.storage.GetObject(ctx, key)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == storage.CodeObjectNotFound {
			return nil, "", apperr.New(apperr.KindNotFound, public.CodeInvalidInput, "attachment not found")
		}
		return nil, "", apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "failed to read media object").WithRetryable(true)
	}
	defer func() { _ = body.Close() }()
	if info.ContentLength > MaxUploadBytes {
		return nil, "", apperr.FieldError(public.CodeInvalidInput, "attachment exceeds size limit", "storage_key", apperr.ViolationMaxValue, "attachment exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(body, MaxUploadBytes+1))
	if err != nil {
		return nil, "", apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "failed to read media object body").WithRetryable(true)
	}
	if len(data) == 0 || len(data) > MaxUploadBytes {
		return nil, "", apperr.FieldError(public.CodeInvalidInput, "attachment size out of bounds", "storage_key", apperr.ViolationOutOfRange, "attachment size is out of bounds")
	}
	return data, mimeType, nil
}

// ResolveBatch loads tenant-owned storage keys and encodes them as base64 data URLs for model replay.
func (s *Store) ResolveBatch(ctx context.Context, tenantID uuid.UUID, keys []string) (map[string]string, error) {
	if s == nil || s.storage == nil {
		return nil, errors.New("media storage is not configured")
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		if _, exists := out[key]; exists {
			continue
		}
		data, mimeType, err := s.Get(ctx, tenantID, key)
		if err != nil {
			return nil, err
		}
		out[key] = FormatDataURL(mimeType, data)
	}
	return out, nil
}

// FormatDataURL encodes raw bytes into a standard base64 data URL.
func FormatDataURL(mimeType string, data []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// NewStorageKey generates a canonical tenant-scoped object storage key.
func NewStorageKey(tenantID uuid.UUID, scope, mimeType string) (string, error) {
	if tenantID == uuid.Nil() {
		return "", apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if scope != ScopeChat && scope != ScopeMedia {
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid media scope", "scope", apperr.ViolationInvalidEnum, "scope must be chat or media")
	}
	ext, ok := extensionForMIME(mimeType)
	if !ok {
		return "", apperr.FieldError(public.CodeInvalidInput, "unsupported attachment media type", "content_type", apperr.ViolationNotAllowed, "unsupported content type")
	}
	return "tenants/" + tenantID.String() + "/" + scope + "/" + uuid.NewV7().String() + ext, nil
}

// ValidateTenantKey verifies that key strictly matches tenants/<tenantID>/<scope>/<uuidv7><ext>.
func ValidateTenantKey(tenantID uuid.UUID, key string) (string, string, string, error) {
	if !hasSafeKeySyntax(tenantID, key) {
		return "", "", "", invalidStorageKeyError()
	}
	parts := strings.Split(key, "/")
	if len(parts) != 4 || parts[0] != "tenants" || parts[1] != tenantID.String() {
		return "", "", "", invalidStorageKeyError()
	}
	scope := parts[2]
	if scope != ScopeChat && scope != ScopeMedia {
		return "", "", "", invalidStorageKeyError()
	}
	file := parts[3]
	mimeType, ok := validateKeyFilename(file)
	if !ok {
		return "", "", "", invalidStorageKeyError()
	}
	return scope, file, mimeType, nil
}

func hasSafeKeySyntax(tenantID uuid.UUID, key string) bool {
	return tenantID != uuid.Nil() && key != "" && !strings.Contains(key, "..") && !strings.ContainsRune(key, '\\')
}

func validateKeyFilename(file string) (string, bool) {
	dot := strings.LastIndexByte(file, '.')
	if dot <= 0 || dot == len(file)-1 {
		return "", false
	}
	stem, ext := file[:dot], file[dot:]
	id, err := uuid.Parse(stem)
	if err != nil || id == uuid.Nil() || id[6]>>4 != 7 || id[8]>>6 != 2 || id.String() != stem {
		return "", false
	}
	return mimeForExtension(ext)
}

// ValidateAndProcessImage validates image bytes by magic bytes and dimensions, and downscales if needed.
func ValidateAndProcessImage(raw []byte, detail string) (ProcessedImage, error) {
	normalizedDetail, detected, cfg, format, err := inspectImageInput(raw, detail)
	if err != nil {
		return ProcessedImage{}, err
	}
	targetW, targetH := cfg.Width, cfg.Height
	if normalizedDetail == DetailHigh {
		targetW, targetH = fitWithinMaxDimension(cfg.Width, cfg.Height, PromptImageMaxDimension)
	}
	if format != "gif" && targetW == cfg.Width && targetH == cfg.Height {
		return ProcessedImage{
			Data:      bytes.Clone(raw),
			MIMEType:  detected,
			Width:     cfg.Width,
			Height:    cfg.Height,
			Detail:    normalizedDetail,
			SizeBytes: int64(len(raw)),
		}, nil
	}
	return transcodeImage(raw, format, targetW, targetH, normalizedDetail)
}

func inspectImageInput(raw []byte, detail string) (string, string, image.Config, string, error) {
	if len(raw) == 0 {
		return "", "", image.Config{}, "", errors.New("media file is empty")
	}
	if len(raw) > MaxUploadBytes {
		return "", "", image.Config{}, "", fmt.Errorf("media file exceeds maximum size of %d bytes", MaxUploadBytes)
	}
	switch detail {
	case "", DetailHigh:
		detail = DetailHigh
	case DetailOriginal:
	default:
		return "", "", image.Config{}, "", errors.New("detail must be high or original")
	}
	detected := detectImageMIME(raw)
	if detected == "" {
		return "", "", image.Config{}, "", errors.New("unsupported media format; allowed image formats are PNG, JPEG, GIF, and WebP")
	}
	cfg, format, err := validateImageHeader(raw)
	if err != nil {
		return "", "", image.Config{}, "", err
	}
	return detail, detected, cfg, format, nil
}

func transcodeImage(raw []byte, format string, targetW, targetH int, detail string) (ProcessedImage, error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return ProcessedImage{}, errors.New("failed to decode image")
	}
	outImg := src
	if bounds := src.Bounds(); targetW != bounds.Dx() || targetH != bounds.Dy() {
		dst := image.NewNRGBA(image.Rect(0, 0, targetW, targetH))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
		outImg = dst
	}
	var buf bytes.Buffer
	outMIME := mimePNG
	if format == "jpeg" {
		outMIME = mimeJPEG
		if encErr := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: jpegQuality}); encErr != nil {
			return ProcessedImage{}, errors.New("failed to encode jpeg image")
		}
	} else {
		if encErr := png.Encode(&buf, outImg); encErr != nil {
			return ProcessedImage{}, errors.New("failed to encode png image")
		}
	}
	outBytes := buf.Bytes()
	if len(outBytes) > MaxUploadBytes {
		return ProcessedImage{}, fmt.Errorf("processed image exceeds maximum size of %d bytes", MaxUploadBytes)
	}
	return ProcessedImage{
		Data:      outBytes,
		MIMEType:  outMIME,
		Width:     targetW,
		Height:    targetH,
		Detail:    detail,
		SizeBytes: int64(len(outBytes)),
	}, nil
}

// ValidateAttachmentBytes verifies uploaded attachment bytes via magic-byte sniffing and strict MIME allowlisting.
func ValidateAttachmentBytes(filename, declaredContentType string, raw []byte) (ValidatedAttachment, error) {
	if len(raw) == 0 {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "attachment data is required", "data", apperr.ViolationRequired, "data is required")
	}
	if len(raw) > MaxUploadBytes {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, fmt.Sprintf("attachment exceeds maximum size of %d bytes", MaxUploadBytes), "data", apperr.ViolationMaxValue, "attachment is too large")
	}
	name := SanitizeFilename(filename)
	declared := normalizeMIME(declaredContentType)

	if imgMIME := detectImageMIME(raw); imgMIME != "" {
		if declared != "" && !isAllowedImageMIME(declared) {
			return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "declared content_type does not match image content", "content_type", apperr.ViolationMismatch, "content_type mismatch")
		}
		cfg, _, err := validateImageHeader(raw)
		if err != nil {
			return ValidatedAttachment{}, apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid image attachment", "data", apperr.ViolationInvalidFormat, "invalid image header or dimensions")
		}
		return ValidatedAttachment{
			Kind:      KindImage,
			MIMEType:  imgMIME,
			Name:      name,
			Data:      bytes.Clone(raw),
			SizeBytes: int64(len(raw)),
			Width:     cfg.Width,
			Height:    cfg.Height,
		}, nil
	}

	if bytes.HasPrefix(raw, []byte("%PDF-")) {
		if declared != "" && declared != mimePDF && declared != "application/octet-stream" {
			return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "declared content_type does not match PDF content", "content_type", apperr.ViolationMismatch, "content_type mismatch")
		}
		return ValidatedAttachment{
			Kind:      KindFile,
			MIMEType:  mimePDF,
			Name:      name,
			Data:      bytes.Clone(raw),
			SizeBytes: int64(len(raw)),
		}, nil
	}

	if textMIME, ok := detectAllowedTextFile(name, declared, raw); ok {
		return ValidatedAttachment{
			Kind:      KindFile,
			MIMEType:  textMIME,
			Name:      name,
			Data:      bytes.Clone(raw),
			SizeBytes: int64(len(raw)),
		}, nil
	}

	return ValidatedAttachment{}, apperr.FieldError(
		public.CodeInvalidInput,
		"unsupported attachment format; allowed formats are PNG, JPEG, GIF, WebP, PDF, and UTF-8 text files",
		"content_type",
		apperr.ViolationNotAllowed,
		"unsupported attachment format",
	)
}

// ParseAndValidateDataURL validates an inline base64 data URL submitted directly on ChatInput.
func ParseAndValidateDataURL(rawURL, filename, expectedKind string) (ValidatedAttachment, error) {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(trimmed, "data:") {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "inline attachment must use a base64 data URL", "attachments", apperr.ViolationInvalidFormat, "expected data:<mime>;base64,... URL")
	}
	rest := trimmed[len("data:"):]
	meta, b64, ok := strings.Cut(rest, ";base64,")
	if !ok || strings.TrimSpace(meta) == "" || strings.TrimSpace(b64) == "" {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "invalid base64 data URL", "attachments", apperr.ViolationInvalidFormat, "expected data:<mime>;base64,... URL")
	}
	maxB64 := (MaxInlineDataURLBytes+2)/3*4 + 4
	if len(b64) > maxB64 {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "inline attachment exceeds maximum size", "attachments", apperr.ViolationMaxValue, "inline attachment is too large")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 || len(raw) > MaxInlineDataURLBytes {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "invalid base64 attachment payload", "attachments", apperr.ViolationInvalidFormat, "invalid base64 payload")
	}
	validated, err := ValidateAttachmentBytes(filename, meta, raw)
	if err != nil {
		return ValidatedAttachment{}, err
	}
	if expectedKind != "" && expectedKind != validated.Kind {
		return ValidatedAttachment{}, apperr.FieldError(public.CodeInvalidInput, "attachment kind does not match content", "attachments", apperr.ViolationMismatch, "attachment kind mismatch")
	}
	return validated, nil
}

// SanitizeFilename strips directory components and control characters for safe display.
func SanitizeFilename(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	cleaned = path.Base(cleaned)
	if cleaned == "" || cleaned == "." || cleaned == "/" || cleaned == ".." {
		return defaultAttachmentName
	}
	var b strings.Builder
	b.Grow(min(len(cleaned), MaxFilenameBytes))
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > MaxFilenameBytes {
			break
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return defaultAttachmentName
	}
	return out
}

// KindForMIME returns KindImage for allowed image MIME types and KindFile for allowed file types.
func KindForMIME(mimeType string) string {
	if isAllowedImageMIME(normalizeMIME(mimeType)) {
		return KindImage
	}
	return KindFile
}

// DetectImageMIME sniffs raw bytes and returns an allowed image MIME type or "".
func DetectImageMIME(raw []byte) string {
	return detectImageMIME(raw)
}

func detectImageMIME(raw []byte) string {
	detected := normalizeMIME(http.DetectContentType(raw))
	if isAllowedImageMIME(detected) {
		return detected
	}
	if len(raw) >= 12 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WEBP" {
		return mimeWebP
	}
	return ""
}

func validateImageHeader(raw []byte) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return image.Config{}, "", errors.New("image header could not be decoded")
	}
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "png", "jpeg", "gif", "webp":
	default:
		return image.Config{}, "", errors.New("unsupported image format; allowed formats are PNG, JPEG, GIF, and WebP")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxImageDimension || cfg.Height > MaxImageDimension {
		return image.Config{}, "", errors.New("image dimensions exceed allowed bounds")
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
		return image.Config{}, "", errors.New("image pixel count exceeds allowed limit")
	}
	if int64(cfg.Width)*int64(cfg.Height)*decodedBytesPerPixel(cfg.ColorModel) > MaxDecodedBytes {
		return image.Config{}, "", errors.New("decoded image size exceeds allowed limit")
	}
	return cfg, format, nil
}

func decodedBytesPerPixel(cm color.Model) int64 {
	switch cm {
	case color.NRGBA64Model, color.RGBA64Model:
		return 8
	case color.Gray16Model:
		return 2
	default:
		return 4
	}
}

func fitWithinMaxDimension(w, h, maxDim int) (int, int) {
	if w <= maxDim && h <= maxDim {
		return w, h
	}
	scale := float64(maxDim) / float64(max(w, h))
	outW := max(int(math.Round(float64(w)*scale)), 1)
	outH := max(int(math.Round(float64(h)*scale)), 1)
	return outW, outH
}

func detectAllowedTextFile(name, declared string, raw []byte) (string, bool) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	// Reject HTML and SVG payloads so active content cannot slip through as text.
	sniffed := normalizeMIME(http.DetectContentType(raw))
	if sniffed == "text/html" || sniffed == "image/svg+xml" || declared == "text/html" || declared == "image/svg+xml" {
		return "", false
	}
	lower := strings.ToLower(name)
	switch declared {
	case mimeTextPlain, mimeTextMarkdown, mimeTextCSV, mimeJSON:
		return declared, true
	case "", "application/octet-stream":
		switch {
		case strings.HasSuffix(lower, ".md"), strings.HasSuffix(lower, ".markdown"):
			return mimeTextMarkdown, true
		case strings.HasSuffix(lower, ".csv"):
			return mimeTextCSV, true
		case strings.HasSuffix(lower, ".json"):
			return mimeJSON, true
		case strings.HasSuffix(lower, ".txt"), strings.HasSuffix(lower, ".log"), strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
			return mimeTextPlain, true
		}
	}
	return "", false
}

func normalizeMIME(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(mediaType))
}

func isAllowedImageMIME(mediaType string) bool {
	switch mediaType {
	case mimePNG, mimeJPEG, mimeGIF, mimeWebP:
		return true
	default:
		return false
	}
}

func extensionForMIME(mimeType string) (string, bool) {
	switch normalizeMIME(mimeType) {
	case mimePNG:
		return ".png", true
	case mimeJPEG:
		return ".jpg", true
	case mimeGIF:
		return ".gif", true
	case mimeWebP:
		return ".webp", true
	case mimePDF:
		return ".pdf", true
	case mimeTextPlain:
		return ".txt", true
	case mimeTextMarkdown:
		return ".md", true
	case mimeTextCSV:
		return ".csv", true
	case mimeJSON:
		return ".json", true
	default:
		return "", false
	}
}

func mimeForExtension(ext string) (string, bool) {
	switch strings.ToLower(ext) {
	case ".png":
		return mimePNG, true
	case ".jpg", ".jpeg":
		return mimeJPEG, true
	case ".gif":
		return mimeGIF, true
	case ".webp":
		return mimeWebP, true
	case ".pdf":
		return mimePDF, true
	case ".txt":
		return mimeTextPlain, true
	case ".md":
		return mimeTextMarkdown, true
	case ".csv":
		return mimeTextCSV, true
	case ".json":
		return mimeJSON, true
	default:
		return "", false
	}
}

func invalidStorageKeyError() error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid attachment storage_key", "storage_key", apperr.ViolationInvalidFormat, "invalid storage_key")
}
