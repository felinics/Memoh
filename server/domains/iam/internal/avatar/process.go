// Package avatar handles server-side image sanitization, object key validation,
// SSRF-hardened external avatar ingest, and object storage operations for IAM.
package avatar

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	_ "image/gif"  // Register GIF decoder for avatar sanitization.
	_ "image/jpeg" // Register JPEG decoder for avatar sanitization.
	"image/png"
	"mime"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // Register WebP decoder for avatar sanitization.

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// MaxInputBytes is the maximum accepted raw avatar payload size (2 MiB).
	MaxInputBytes = public.AvatarMaxBytes
	// MaxDimension is the maximum accepted input width or height before full image decode.
	MaxDimension = 4096
	// MaxPixels is the maximum accepted input pixel count (width * height) before full image decode.
	MaxPixels = 16_777_216
	// MaxDecodedBytes caps the estimated decoded raster memory (width * height * bytesPerPixel) to 64 MiB
	// so 16-bit RGBA images (8 bytes/pixel) cannot double per-slot heap allocation.
	MaxDecodedBytes int64 = 64 << 20
	// OutputSize is the square output width and height in pixels for every stored avatar.
	OutputSize = 256
	// OutputContentType is the canonical MIME type for all re-encoded avatars.
	OutputContentType = "image/png"

	bytesPerPixel8BitRGBA   = 4
	bytesPerPixel16BitRGBA  = 8
	bytesPerPixel16BitGray  = 2
	maxConcurrentDecodesCap = 4
	decodeSlotWaitTimeout   = 5 * time.Second
)

var decodeSem = make(chan struct{}, defaultMaxConcurrentDecodes())

// Process validates raw image bytes against size, magic-byte MIME, and dimension bounds,
// center-crops to a square, resizes to 256x256, and re-encodes as a clean metadata-free PNG.
func Process(raw []byte) ([]byte, error) {
	return ProcessContext(context.Background(), raw)
}

// ProcessContext validates and sanitizes raw image bytes while enforcing a bounded process-wide
// decode concurrency semaphore so simultaneous large uploads cannot spike pod memory.
func ProcessContext(ctx context.Context, raw []byte) ([]byte, error) {
	return processWithSemaphore(ctx, raw, decodeSem, decodeSlotWaitTimeout)
}

func defaultMaxConcurrentDecodes() int {
	return min(max(runtime.GOMAXPROCS(0), 1), maxConcurrentDecodesCap)
}

func processWithSemaphore(ctx context.Context, raw []byte, sem chan struct{}, waitTimeout time.Duration) ([]byte, error) {
	if err := validateRawAvatarInput(raw); err != nil {
		return nil, err
	}
	if err := validateImageHeader(raw); err != nil {
		return nil, err
	}
	release, err := acquireDecodeSlot(ctx, sem, waitTimeout)
	if err != nil {
		return nil, err
	}
	defer release()

	src, decodedFormat, err := decodeValidatedImage(raw)
	if err != nil {
		return nil, err
	}
	orientation := exifOrientationMin
	if decodedFormat == "jpeg" {
		orientation = readJPEGEXIFOrientation(raw)
	}
	return cropResizeAndEncodePNG(src, orientation)
}

func acquireDecodeSlot(ctx context.Context, sem chan struct{}, waitTimeout time.Duration) (func(), error) {
	// Fast non-blocking path avoids allocating a timer under normal load.
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	default:
	}

	if err := ctx.Err(); err != nil {
		return nil, decodeWaitError(err)
	}

	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, decodeWaitError(ctx.Err())
	case <-timer.C:
		return nil, avatarDecodeBusyError()
	}
}

func decodeWaitError(err error) error {
	if errors.Is(err, context.Canceled) {
		return apperr.Wrap(err, apperr.KindCanceled, apperr.CodeRPCCanceled, "avatar image processing canceled")
	}
	return avatarDecodeBusyError()
}

func avatarDecodeBusyError() error {
	return apperr.New(
		apperr.KindRateLimited,
		public.CodeRateLimited,
		"avatar image processing is temporarily busy; please retry",
	).WithRetryable(true)
}

func validateRawAvatarInput(raw []byte) error {
	if len(raw) == 0 {
		return apperr.FieldError(
			public.CodeAvatarInvalidImage,
			"avatar image data is required",
			"image_data",
			apperr.ViolationRequired,
			"image_data is required",
		)
	}
	if len(raw) > MaxInputBytes {
		return avatarTooLargeError()
	}
	detected := normalizeMediaType(http.DetectContentType(raw))
	if !isAllowedImageMIME(detected) {
		return invalidAvatarImage("unsupported avatar image format; allowed formats are PNG, JPEG, GIF, and WebP")
	}
	return nil
}

func validateImageHeader(raw []byte) error {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return wrapInvalidAvatarImage(err, "avatar image header could not be decoded")
	}
	if !isAllowedImageFormat(format) {
		return invalidAvatarImage("unsupported avatar image format; allowed formats are PNG, JPEG, GIF, and WebP")
	}
	if err := validateDimensions(cfg.Width, cfg.Height); err != nil {
		return err
	}
	if int64(cfg.Width)*int64(cfg.Height)*decodedBytesPerPixel(cfg.ColorModel) > MaxDecodedBytes {
		return invalidAvatarImage("avatar image decoded size exceeds allowed limit")
	}
	return nil
}

func decodedBytesPerPixel(cm color.Model) int64 {
	switch cm {
	case color.NRGBA64Model, color.RGBA64Model:
		return bytesPerPixel16BitRGBA
	case color.Gray16Model:
		return bytesPerPixel16BitGray
	default:
		return bytesPerPixel8BitRGBA
	}
}

func decodeValidatedImage(raw []byte) (image.Image, string, error) {
	src, decodedFormat, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", wrapInvalidAvatarImage(err, "avatar image could not be decoded")
	}
	if !isAllowedImageFormat(decodedFormat) {
		return nil, "", invalidAvatarImage("unsupported avatar image format; allowed formats are PNG, JPEG, GIF, and WebP")
	}
	bounds := src.Bounds()
	if dimErr := validateDimensions(bounds.Dx(), bounds.Dy()); dimErr != nil {
		return nil, "", dimErr
	}
	if int64(bounds.Dx())*int64(bounds.Dy())*decodedBytesPerPixel(src.ColorModel()) > MaxDecodedBytes {
		return nil, "", invalidAvatarImage("avatar image decoded size exceeds allowed limit")
	}
	return src, strings.ToLower(strings.TrimSpace(decodedFormat)), nil
}

func validateDimensions(w, h int) error {
	if w <= 0 || h <= 0 || w > MaxDimension || h > MaxDimension {
		return invalidAvatarImage("avatar image dimensions exceed allowed bounds")
	}
	if int64(w)*int64(h) > MaxPixels {
		return invalidAvatarImage("avatar image pixel count exceeds allowed limit")
	}
	return nil
}

func cropResizeAndEncodePNG(src image.Image, orientation int) ([]byte, error) {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	side := min(w, h)
	flipX, flipY := orientationFlipsSourceAxes(orientation)
	cropX := bounds.Min.X + (w-side)/2
	if flipX {
		cropX = bounds.Min.X + (w-side+1)/2
	}
	cropY := bounds.Min.Y + (h-side)/2
	if flipY {
		cropY = bounds.Min.Y + (h-side+1)/2
	}
	cropRect := image.Rect(cropX, cropY, cropX+side, cropY+side)

	dst := image.NewRGBA(image.Rect(0, 0, OutputSize, OutputSize))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, cropRect, xdraw.Src, nil)
	dst = applyOrientationRGBA(dst, orientation)

	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to encode avatar image")
	}
	return out.Bytes(), nil
}

// ValidateDeclaredContentType rejects explicitly supplied non-image MIME types such as SVG or HTML
// while permitting an omitted content_type so callers may rely purely on magic-byte sniffing.
func ValidateDeclaredContentType(rawContentType string) error {
	trimmed := strings.TrimSpace(rawContentType)
	if trimmed == "" {
		return nil
	}
	norm := normalizeMediaType(trimmed)
	if !isAllowedImageMIME(norm) {
		return apperr.FieldError(
			public.CodeAvatarInvalidImage,
			"unsupported avatar content_type; allowed types are image/png, image/jpeg, image/gif, and image/webp",
			"content_type",
			apperr.ViolationNotAllowed,
			"unsupported content_type",
		)
	}
	return nil
}

func normalizeMediaType(raw string) string {
	media, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(media))
}

func isAllowedImageMIME(media string) bool {
	switch media {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func isAllowedImageFormat(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpeg", "png", "gif", "webp":
		return true
	default:
		return false
	}
}

func avatarTooLargeError() error {
	return apperr.FieldErrorWithParams(
		public.CodeAvatarTooLarge,
		"avatar image exceeds maximum size of 2 MiB",
		"image_data",
		apperr.ViolationMaxValue,
		"exceeds maximum allowed size",
		map[string]string{"max_bytes": strconv.Itoa(MaxInputBytes)},
	)
}

func invalidAvatarImage(msg string) error {
	return apperr.FieldError(public.CodeAvatarInvalidImage, msg, "image_data", apperr.ViolationInvalidFormat, msg)
}

func wrapInvalidAvatarImage(err error, msg string) error {
	return apperr.WrapFieldError(err, public.CodeAvatarInvalidImage, msg, "image_data", apperr.ViolationInvalidFormat, msg)
}
