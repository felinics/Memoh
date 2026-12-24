package avatar_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/akazwz/webp"
	"go.opentelemetry.io/otel"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/avatar"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/storage"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

// Minimal valid 1x1 lossless VP8L WebP image (RFC 9649).
const sampleWebPBase64 = "UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA="

type roundTripFunc func(*http.Request) (*http.Response, error)

type fakeObjectStorage struct {
	mu           sync.Mutex
	objects      map[string][]byte
	lastPutInput storage.PutObjectInput
	putErr       error
	headErr      error
	getErr       error
	deleteErr    error
	deletes      []string
}

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func newFakeObjectStorage() *fakeObjectStorage {
	return &fakeObjectStorage{objects: make(map[string][]byte)}
}

func (f *fakeObjectStorage) PutObject(_ context.Context, in storage.PutObjectInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	if in.ContentType != "image/webp" {
		return errors.New("unexpected content type: " + in.ContentType)
	}
	raw, err := io.ReadAll(in.Body)
	if err != nil {
		return err
	}
	if int64(len(raw)) != in.ContentLength {
		return errors.New("content length mismatch")
	}
	f.lastPutInput = in
	f.objects[in.Key] = raw
	return nil
}

func (f *fakeObjectStorage) HeadObject(_ context.Context, key string) (storage.ObjectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.headErr != nil {
		return storage.ObjectInfo{}, f.headErr
	}
	raw, ok := f.objects[key]
	if !ok {
		return storage.ObjectInfo{}, apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "not found")
	}
	return storage.ObjectInfo{
		ContentLength: int64(len(raw)),
		ContentType:   avatar.OutputContentType,
	}, nil
}

func (f *fakeObjectStorage) GetObject(_ context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, storage.ObjectInfo{}, f.getErr
	}
	raw, ok := f.objects[key]
	if !ok {
		return nil, storage.ObjectInfo{}, apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "not found")
	}
	cloned := bytes.Clone(raw)
	return io.NopCloser(bytes.NewReader(cloned)), storage.ObjectInfo{
		ContentLength: int64(len(cloned)),
		ContentType:   avatar.OutputContentType,
	}, nil
}

func (f *fakeObjectStorage) DeleteObject(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, key)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.objects[key]; !ok {
		return apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "not found")
	}
	delete(f.objects, key)
	return nil
}

func TestProcessSupportedFormatsCenterCropAndMetadataStrip(t *testing.T) {
	t.Parallel()

	// 1. PNG rectangular 400x200: left/right 100px wings are red, center 200x200 is green.
	//    Add a tEXt metadata chunk to verify re-encoding strips all metadata.
	rectImg := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for y := range 200 {
		for x := range 400 {
			if x >= 100 && x < 300 {
				rectImg.SetRGBA(x, y, color.RGBA{R: 0, G: 200, B: 0, A: 255})
			} else {
				rectImg.SetRGBA(x, y, color.RGBA{R: 220, G: 0, B: 0, A: 255})
			}
		}
	}
	var rawPNGBuf bytes.Buffer
	if err := png.Encode(&rawPNGBuf, rectImg); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	pngWithMeta := injectPNGTextChunk(rawPNGBuf.Bytes(), "Comment", "SECRET_EXIF_PAYLOAD")
	if !bytes.Contains(pngWithMeta, []byte("SECRET_EXIF_PAYLOAD")) {
		t.Fatal("test fixture missing injected PNG text metadata")
	}

	outWebP, err := avatar.Process(pngWithMeta)
	if err != nil {
		t.Fatalf("Process(PNG) failed: %v", err)
	}
	assertValid256WebP(t, outWebP)
	if bytes.Contains(outWebP, []byte("SECRET_EXIF_PAYLOAD")) || bytes.Contains(outWebP, []byte("tEXt")) {
		t.Fatal("Process(PNG) failed to strip tEXt metadata chunk")
	}
	decoded, err := webp.Decode(bytes.NewReader(outWebP))
	if err != nil {
		t.Fatalf("webp.Decode(outWebP): %v", err)
	}
	// Verify center-crop kept the green center and discarded the red left/right wings.
	for _, pt := range []image.Point{{X: 10, Y: 10}, {X: 128, Y: 128}, {X: 245, Y: 245}} {
		r, g, b, _ := decoded.At(pt.X, pt.Y).RGBA()
		if g < 0x9000 || r > 0x2000 || b > 0x2000 {
			t.Fatalf("pixel %v after center crop = (%x,%x,%x), want green center", pt, r, g, b)
		}
	}

	// 2. JPEG with injected EXIF APP1 segment.
	var jpgBuf bytes.Buffer
	if jpgErr := jpeg.Encode(&jpgBuf, makeSolidImage(64, 96, color.RGBA{R: 20, G: 80, B: 200, A: 255}), &jpeg.Options{Quality: 90}); jpgErr != nil {
		t.Fatalf("jpeg.Encode: %v", jpgErr)
	}
	jpgWithExif := injectJPEGExif(jpgBuf.Bytes(), "SECRET_GPS_COORDINATES")
	if !bytes.Contains(jpgWithExif, []byte("SECRET_GPS_COORDINATES")) {
		t.Fatal("test fixture missing injected JPEG EXIF")
	}
	outJPG, err := avatar.Process(jpgWithExif)
	if err != nil {
		t.Fatalf("Process(JPEG) failed: %v", err)
	}
	assertValid256WebP(t, outJPG)
	if bytes.Contains(outJPG, []byte("SECRET_GPS_COORDINATES")) || bytes.Contains(outJPG, []byte("Exif")) {
		t.Fatal("Process(JPEG) failed to strip EXIF segment")
	}

	// 3. GIF input.
	var gifBuf bytes.Buffer
	if gifErr := gif.Encode(&gifBuf, makeSolidImage(40, 40, color.RGBA{R: 250, G: 180, B: 10, A: 255}), nil); gifErr != nil {
		t.Fatalf("gif.Encode: %v", gifErr)
	}
	outGIF, err := avatar.Process(gifBuf.Bytes())
	if err != nil {
		t.Fatalf("Process(GIF) failed: %v", err)
	}
	assertValid256WebP(t, outGIF)

	// 4. WebP input.
	webpBytes, err := base64.StdEncoding.DecodeString(sampleWebPBase64)
	if err != nil {
		t.Fatalf("decode webp fixture: %v", err)
	}
	if ct := http.DetectContentType(webpBytes); ct != "image/webp" {
		t.Fatalf("fixture DetectContentType = %q, want image/webp", ct)
	}
	outFromWebP, err := avatar.Process(webpBytes)
	if err != nil {
		t.Fatalf("Process(WebP) failed: %v", err)
	}
	assertValid256WebP(t, outFromWebP)
}

func TestProcessPicksSmallerOfLossyAndLosslessWebP(t *testing.T) {
	t.Parallel()

	flat, err := avatar.Process(encodeTestPNG(t, 64, 64))
	if err != nil {
		t.Fatalf("Process(flat) failed: %v", err)
	}
	assertValid256WebP(t, flat)
	if !bytes.Contains(flat[:16], []byte("VP8L")) {
		t.Fatalf("flat avatar chunk = %q, want lossless VP8L", flat[12:16])
	}

	photo := image.NewRGBA(image.Rect(0, 0, 256, 256))
	seed := uint32(1)
	for i := range photo.Pix {
		seed = seed*1664525 + 1013904223
		photo.Pix[i] = 96 + uint8(seed>>27)
		if i%4 == 3 {
			photo.Pix[i] = 255
		}
	}
	var photoPNG bytes.Buffer
	if encodeErr := png.Encode(&photoPNG, photo); encodeErr != nil {
		t.Fatalf("png.Encode: %v", encodeErr)
	}
	out, err := avatar.Process(photoPNG.Bytes())
	if err != nil {
		t.Fatalf("Process(photo) failed: %v", err)
	}
	assertValid256WebP(t, out)
	if !bytes.Contains(out[:16], []byte("VP8 ")) {
		t.Fatalf("photo avatar chunk = %q, want lossy VP8", out[12:16])
	}
	// The photo is already 256x256, so its size must fall between the neighboring qualities of 90.
	var coarser, finer bytes.Buffer
	if encodeErr := errors.Join(
		webp.Encode(&coarser, photo, &webp.Options{Quality: 85}),
		webp.Encode(&finer, photo, &webp.Options{Quality: 95}),
	); encodeErr != nil {
		t.Fatalf("webp.Encode: %v", encodeErr)
	}
	if len(out) <= coarser.Len() || len(out) >= finer.Len() {
		t.Fatalf("lossy WebP = %d bytes, want between quality 85 (%d) and 95 (%d)", len(out), coarser.Len(), finer.Len())
	}
}

func TestProcessPreservesTransparencyAndLossyWebPColors(t *testing.T) {
	t.Parallel()

	half := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := 32; x < 64; x++ {
			half.SetNRGBA(x, y, color.NRGBA{R: 200, G: 40, B: 40, A: 255})
		}
	}
	var halfPNG bytes.Buffer
	if err := png.Encode(&halfPNG, half); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	decoded := processAndDecode(t, halfPNG.Bytes())
	if _, _, _, a := decoded.At(32, 128).RGBA(); a != 0 {
		t.Fatalf("transparent half alpha = %#x, want 0", a)
	}
	if _, _, _, a := decoded.At(224, 128).RGBA(); a != 0xffff {
		t.Fatalf("opaque half alpha = %#x, want 0xffff", a)
	}

	// Lossy WebP stores limited-range YCbCr; decoding it as full range would turn white into gray.
	for _, want := range []color.RGBA{{R: 255, G: 255, B: 255, A: 255}, {A: 255}} {
		var lossy bytes.Buffer
		if err := webp.Encode(&lossy, makeSolidImage(64, 64, want), nil); err != nil {
			t.Fatalf("webp.Encode: %v", err)
		}
		got, _ := color.RGBAModel.Convert(processAndDecode(t, lossy.Bytes()).At(128, 128)).(color.RGBA)
		if absDiff(got.R, want.R) > 2 || absDiff(got.G, want.G) > 2 || absDiff(got.B, want.B) > 2 {
			t.Fatalf("lossy WebP color = %v, want %v", got, want)
		}
	}
}

func TestProcessAnimatedWebPUsesFirstFrame(t *testing.T) {
	t.Parallel()

	var animated bytes.Buffer
	if err := webp.EncodeAll(&animated, &webp.Animation{
		Images: []image.Image{
			makeSolidImage(64, 64, color.RGBA{R: 20, G: 200, B: 20, A: 255}),
			makeSolidImage(64, 64, color.RGBA{R: 200, G: 20, B: 20, A: 255}),
		},
		Delay: []time.Duration{100 * time.Millisecond, 100 * time.Millisecond},
	}, nil); err != nil {
		t.Fatalf("webp.EncodeAll: %v", err)
	}
	if !bytes.Contains(animated.Bytes(), []byte("ANMF")) {
		t.Fatal("test fixture is not an animation")
	}
	decoded := processAndDecode(t, animated.Bytes())
	r, g, b, _ := decoded.At(128, 128).RGBA()
	if g < 0xb000 || r > 0x3000 || b > 0x3000 {
		t.Fatalf("animated WebP pixel = (%x,%x,%x), want green first frame", r, g, b)
	}
}

func TestProcessBudgetsAnimatedWebPFrameBuffers(t *testing.T) {
	t.Parallel()

	var small bytes.Buffer
	if err := webp.EncodeAll(&small, &webp.Animation{
		Images: []image.Image{
			makeSolidImage(16, 16, color.RGBA{R: 20, G: 200, B: 20, A: 255}),
			makeSolidImage(16, 16, color.RGBA{R: 200, G: 20, B: 20, A: 255}),
		},
		Delay: []time.Duration{100 * time.Millisecond, 100 * time.Millisecond},
	}, nil); err != nil {
		t.Fatalf("webp.EncodeAll: %v", err)
	}
	// withCanvas enlarges the canvas in the VP8X header (24-bit width-1 and height-1) around the same small frames.
	withCanvas := func(side uint32) []byte {
		raw := bytes.Clone(small.Bytes())
		for _, offset := range []int{24, 27} {
			raw[offset], raw[offset+1], raw[offset+2] = byte(side-1), byte((side-1)>>8), byte((side-1)>>16)
		}
		return raw
	}

	// 64 MiB / (3 buffers * 4 bytes) allows animations of up to 2364x2364 pixels.
	if _, err := avatar.Process(withCanvas(2364)); err != nil {
		t.Fatalf("Process(2364px animation) failed: %v", err)
	}
	_, err := avatar.Process(withCanvas(2365))
	if err == nil {
		t.Fatal("expected 2365px animation to exceed the decoded size budget")
	}
	_ = apperrtest.RequireCode(t, err, public.CodeAvatarInvalidImage)
}

func TestProcessReleasesDecodeSlotAfterCodecPanic(t *testing.T) {
	t.Parallel()

	// "VPY" is no real WebP chunk, so this format only matches the payload below.
	image.RegisterFormat("webp", "RIFF????WEBPVPY",
		func(io.Reader) (image.Image, error) { panic("decode") },
		func(io.Reader) (image.Config, error) {
			return image.Config{ColorModel: color.NRGBAModel, Width: 1, Height: 1}, nil
		},
	)
	sem := make(chan struct{}, 1)
	_, err := avatar.ProcessWithSemaphoreForTest(t.Context(), []byte("RIFF\x10\x00\x00\x00WEBPVPY "), sem, time.Second)
	if err == nil {
		t.Fatal("expected panicking decoder to fail")
	}
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if len(sem) != 0 {
		t.Fatal("decode slot leaked after codec panic")
	}
}

func TestProcessContainsCodecPanic(t *testing.T) {
	t.Parallel()

	// "VPZ" is no real WebP chunk, so this format only matches the payload below.
	const magic = "RIFF????WEBPVPZ"
	image.RegisterFormat("webp", magic,
		func(io.Reader) (image.Image, error) { panic("decode") },
		func(io.Reader) (image.Config, error) { panic("decode config") },
	)
	out, err := avatar.Process([]byte("RIFF\x10\x00\x00\x00WEBPVPZ "))
	if err == nil || out != nil {
		t.Fatalf("Process(panicking codec) = (%d bytes, %v), want error", len(out), err)
	}
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
}

func processAndDecode(t *testing.T, raw []byte) image.Image {
	t.Helper()
	out, err := avatar.Process(raw)
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertValid256WebP(t, out)
	decoded, err := webp.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("webp.Decode(output): %v", err)
	}
	return decoded
}

func absDiff(a, b uint8) uint8 {
	return max(a, b) - min(a, b)
}

func TestProcessRejectsMaliciousOversizedAndDecompressionBombs(t *testing.T) {
	t.Parallel()

	oversized := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, avatar.MaxInputBytes/4+1)
	if _, err := avatar.Process(oversized); err == nil {
		t.Fatal("expected >2 MiB payload to fail")
	} else {
		_ = apperrtest.RequireCode(t, err, public.CodeAvatarTooLarge)
	}

	invalidCases := map[string][]byte{
		"empty":          nil,
		"svg":            []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html":           []byte(`<!DOCTYPE html><html><body><script>alert(1)</script></body></html>`),
		"xml":            []byte(`<?xml version="1.0" encoding="UTF-8"?><svg/>`),
		"pdf":            []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n"),
		"plain_text":     []byte("hello world not an image"),
		"png_polyglot":   append([]byte("\x89PNG\r\n\x1a\n"), []byte("<script>alert(1)</script>")...),
		"bomb_width":     makeFakePNGHeader(avatar.MaxDimension+1, 16),
		"bomb_height":    makeFakePNGHeader(16, avatar.MaxDimension+1),
		"bomb_huge":      makeFakePNGHeader(100_000, 100_000),
		"zero_dimension": makeFakePNGHeader(0, 10),
	}
	for name, payload := range invalidCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := avatar.Process(payload)
			if err == nil {
				t.Fatalf("expected Process(%s) to fail", name)
			}
			_ = apperrtest.RequireCode(t, err, public.CodeAvatarInvalidImage)
		})
	}
}

func TestValidateDeclaredContentType(t *testing.T) {
	t.Parallel()

	for _, allowed := range []string{"", " ", "image/png", "image/jpeg", "image/gif", "image/webp", "IMAGE/PNG; charset=binary"} {
		if err := avatar.ValidateDeclaredContentType(allowed); err != nil {
			t.Fatalf("ValidateDeclaredContentType(%q) unexpected error: %v", allowed, err)
		}
	}
	for _, rejected := range []string{"image/svg+xml", "text/html", "application/pdf", "image/tiff", "invalid/content/type"} {
		err := avatar.ValidateDeclaredContentType(rejected)
		if err == nil {
			t.Fatalf("expected ValidateDeclaredContentType(%q) to fail", rejected)
		}
		_ = apperrtest.RequireCode(t, err, public.CodeAvatarInvalidImage)
	}
}

func TestKeyGenerationAndStrictPathValidation(t *testing.T) {
	t.Parallel()

	uid := public.NewUserID()
	tid := public.NewTenantID()

	userKey, err := avatar.NewUserKey(uid)
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}
	tenantKey, err := avatar.NewTenantKey(tid)
	if err != nil {
		t.Fatalf("NewTenantKey: %v", err)
	}
	if err := avatar.ValidateKey(userKey); err != nil {
		t.Fatalf("ValidateKey(%q) failed: %v", userKey, err)
	}
	if err := avatar.ValidateKey(tenantKey); err != nil {
		t.Fatalf("ValidateKey(%q) failed: %v", tenantKey, err)
	}

	if _, err := avatar.NewUserKey(public.UserID{}); err == nil {
		t.Fatal("expected zero UserID to fail NewUserKey")
	}
	if _, err := avatar.NewTenantKey(public.TenantID{}); err == nil {
		t.Fatal("expected zero TenantID to fail NewTenantKey")
	}

	verV7 := uuid.NewV7().String() + ".webp"
	verV4 := uuid.NewV4().String() + ".webp"

	badPaths := [][3]string{
		{"admins", uid.String(), verV7},
		{"users", tid.String(), verV7},
		{"tenants", uid.String(), verV7},
		{"users", uid.UUID().String(), verV7},
		{"users", "../" + uid.String(), verV7},
		{"users", uid.String(), "../" + verV7},
		{"users", uid.String(), verV4},
		{"users", uid.String(), strings.ToUpper(verV7)},
		{"users", uid.String(), uuid.NewV7().String() + ".jpg"},
		{"users", uid.String(), uuid.NewV7().String() + ".png"},
		{"users", uid.String(), uuid.NewV7().String() + ".svg"},
		{"users", uid.String(), uuid.Nil().String() + ".webp"},
		{"users", uid.String(), verV7 + "/extra"},
		{"users", uid.String() + "\x00", verV7},
	}
	for _, tc := range badPaths {
		if _, err := avatar.ValidatePath(tc[0], tc[1], tc[2]); err == nil {
			t.Fatalf("expected ValidatePath(%q, %q, %q) to fail", tc[0], tc[1], tc[2])
		}
	}

	for _, badKey := range []string{
		"",
		"users/" + uid.String(),
		"users/" + uid.String() + "/" + verV7 + "/extra",
		"users/../" + uid.String() + "/" + verV7,
		"users\\" + uid.String() + "\\" + verV7,
	} {
		if err := avatar.ValidateKey(badKey); err == nil {
			t.Fatalf("expected ValidateKey(%q) to fail", badKey)
		}
	}
}

func TestStorePutOpenDeleteAndFetchSSRFHardening(t *testing.T) {
	t.Parallel()

	objs := newFakeObjectStorage()
	st := avatar.NewStore(objs, nil)
	if avatar.NewStore(nil, nil) != nil {
		t.Fatal("expected NewStore(nil) to return nil")
	}

	// Put / Open / DeleteBestEffort round-trip.
	validPNG := encodeTestPNG(t, 32, 32)
	key, err := st.NewUserKey(public.NewUserID())
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}
	if putErr := st.Put(t.Context(), key, validPNG); putErr != nil {
		t.Fatalf("Put failed: %v", putErr)
	}
	rc, n, err := st.Open(t.Context(), key)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if n != int64(len(validPNG)) || !bytes.Equal(gotBytes, validPNG) {
		t.Fatalf("Open returned len=%d bytes=%d, want %d", n, len(gotBytes), len(validPNG))
	}
	st.DeleteBestEffort(t.Context(), key)
	if _, _, openErr := st.Open(t.Context(), key); openErr == nil {
		t.Fatal("expected Open after delete to fail")
	} else {
		_ = apperrtest.RequireCode(t, openErr, public.CodeAvatarNotFound)
	}
	// Deleting missing or invalid keys is a safe no-op.
	st.DeleteBestEffort(t.Context(), key)
	st.DeleteBestEffort(t.Context(), "../bad")

	// Default store uses real SSRF-hardened client: blocks http://, loopback, link-local, RFC1918, localhost, and live loopback TLS server.
	loopbackTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validPNG)
	}))
	t.Cleanup(loopbackTLS.Close)

	for _, blockedURL := range []string{
		"",
		"http://avatars.example.com/pic.png",
		"https://127.0.0.1/pic.png",
		"https://[::1]/pic.png",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.1/pic.png",
		"https://localhost/pic.png",
		loopbackTLS.URL + "/pic.png",
	} {
		if _, err := st.FetchAndProcess(t.Context(), blockedURL); err == nil {
			t.Fatalf("expected SSRF-hardened FetchAndProcess(%q) to fail", blockedURL)
		}
	}

	// Controlled RoundTripper tests for HTTPS ingest, redirects, oversized body, SVG spoofing, and status errors.
	customStore := avatar.NewStore(objs, nil, avatar.WithIngestHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case "https://cdn.example.test/ok.png":
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(validPNG)),
					ContentLength: int64(len(validPNG)),
					Request:       r,
				}, nil
			case "https://cdn.example.test/redirect-ok":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://cdn2.example.test/final.png"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "https://cdn2.example.test/final.png":
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(validPNG)),
					ContentLength: int64(len(validPNG)),
					Request:       r,
				}, nil
			case "https://cdn.example.test/redirect-http":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"http://cdn2.example.test/final.png"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "https://cdn.example.test/redirect-private":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://169.254.169.254/latest/meta-data/"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "https://cdn.example.test/redirect-loop":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://cdn.example.test/redirect-loop"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "https://cdn.example.test/oversized-stream":
				huge := bytes.Repeat([]byte("A"), avatar.MaxInputBytes+64)
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(huge)),
					ContentLength: -1,
					Request:       r,
				}, nil
			case "https://cdn.example.test/spoofed-svg":
				svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(svg)),
					ContentLength: int64(len(svg)),
					Request:       r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       http.NoBody,
					Request:    r,
				}, nil
			}
		}),
	}))

	// Happy path + valid HTTPS redirect.
	for _, okURL := range []string{"https://cdn.example.test/ok.png", "https://cdn.example.test/redirect-ok"} {
		out, err := customStore.FetchAndProcess(t.Context(), okURL)
		if err != nil {
			t.Fatalf("FetchAndProcess(%q) failed: %v", okURL, err)
		}
		assertValid256WebP(t, out)
	}

	// Rejected ingest responses.
	for _, badURL := range []string{
		"https://cdn.example.test/redirect-http",
		"https://cdn.example.test/redirect-private",
		"https://cdn.example.test/redirect-loop",
		"https://cdn.example.test/oversized-stream",
		"https://cdn.example.test/spoofed-svg",
		"https://cdn.example.test/missing",
	} {
		if _, fetchErr := customStore.FetchAndProcess(t.Context(), badURL); fetchErr == nil {
			t.Fatalf("expected FetchAndProcess(%q) to fail", badURL)
		}
	}
}

func TestStoreOpenMapsAccessDeniedToDependencyAndNot403(t *testing.T) {
	t.Parallel()

	objs := newFakeObjectStorage()
	st := avatar.NewStore(objs, nil)
	key, err := st.NewUserKey(public.NewUserID())
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}

	objs.getErr = apperr.New(apperr.KindPermissionDenied, storage.CodeAccessDenied, "s3 access denied")
	_, _, openErr := st.Open(t.Context(), key)
	if openErr == nil {
		t.Fatal("expected Open to fail when S3 returns access denied")
	}
	ae := apperrtest.RequireCode(t, openErr, public.CodeStoreFailed)
	if ae.Kind != apperr.KindDependency || !ae.Retryable {
		t.Fatalf("Open(access_denied) = kind=%v retryable=%v, want KindDependency retryable=true", ae.Kind, ae.Retryable)
	}
	if strings.Contains(openErr.Error(), "access_denied") {
		t.Fatalf("Open(access_denied) must not leak storage access denied text: %v", openErr)
	}
}

func TestIngestRedirectLimitExactThreeHopsAndQueryRedaction(t *testing.T) {
	t.Parallel()

	objs := newFakeObjectStorage()
	validPNG := encodeTestPNG(t, 24, 24)
	customStore := avatar.NewStore(objs, nil, avatar.WithIngestHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/hop1":
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://cdn.example.test/hop2"}}, Body: http.NoBody, Request: r}, nil
			case "/hop2":
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://cdn.example.test/hop3"}}, Body: http.NoBody, Request: r}, nil
			case "/hop3":
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://cdn.example.test/hop4"}}, Body: http.NoBody, Request: r}, nil
			case "/hop4":
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(validPNG)),
					ContentLength: int64(len(validPNG)),
					Request:       r,
				}, nil
			case "/hop0":
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://cdn.example.test/hop1"}}, Body: http.NoBody, Request: r}, nil
			case "/secret-transport-err":
				return nil, errors.New("dial tcp timeout")
			case "/secret-redirect-err":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"http://cdn.example.test/downgrade?token=REDIRECT_SECRET_TOKEN"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
			}
		}),
	}))

	// Exactly 3 redirects (/hop1 -> /hop2 -> /hop3 -> /hop4) MUST succeed.
	out, err := customStore.FetchAndProcess(t.Context(), "https://cdn.example.test/hop1")
	if err != nil {
		t.Fatalf("expected 3-hop HTTPS redirect to succeed, got %v", err)
	}
	assertValid256WebP(t, out)

	// 4 redirects (/hop0 -> /hop1 -> /hop2 -> /hop3 -> /hop4) MUST fail.
	if _, fourHopErr := customStore.FetchAndProcess(t.Context(), "https://cdn.example.test/hop0"); fourHopErr == nil {
		t.Fatal("expected 4-hop HTTPS redirect to be rejected")
	}

	// Signed URL query parameters MUST NEVER leak into returned error strings.
	for _, secretURL := range []string{
		"https://cdn.example.test/secret-transport-err?token=SUPER_SECRET_TOKEN&sig=XYZ123",
		"https://cdn.example.test/secret-redirect-err?token=SUPER_SECRET_TOKEN&sig=XYZ123",
		"https://127.0.0.1/private?token=SUPER_SECRET_TOKEN&sig=XYZ123",
	} {
		_, fetchErr := customStore.FetchAndProcess(t.Context(), secretURL)
		if fetchErr == nil {
			t.Fatalf("expected FetchAndProcess(%q) to fail", secretURL)
		}
		if strings.Contains(fetchErr.Error(), "SUPER_SECRET_TOKEN") ||
			strings.Contains(fetchErr.Error(), "REDIRECT_SECRET_TOKEN") ||
			strings.Contains(fetchErr.Error(), "XYZ123") {
			t.Fatalf("FetchAndProcess leaked query secret in error: %v", fetchErr)
		}
	}
}

func TestProcessBoundedConcurrentDecodeSemaphore(t *testing.T) {
	t.Parallel()

	if capSem := avatar.MaxConcurrentDecodesForTest(); capSem < 1 || capSem > 4 {
		t.Fatalf("process-wide decode semaphore cap = %d, want in [1, 4]", capSem)
	}

	validPNG := encodeTestPNG(t, 24, 24)
	sem := make(chan struct{}, 1)
	// Saturate the 1-slot semaphore.
	sem <- struct{}{}
	defer func() { <-sem }()

	// Waiting past waitTimeout fails cleanly with retryable KindRateLimited.
	_, busyErr := avatar.ProcessWithSemaphoreForTest(t.Context(), validPNG, sem, 20*time.Millisecond)
	if busyErr == nil {
		t.Fatal("expected saturated semaphore to return busy error")
	}
	busyAE := apperrtest.RequireCode(t, busyErr, public.CodeRateLimited)
	if busyAE.Kind != apperr.KindRateLimited || !busyAE.Retryable {
		t.Fatalf("busy error = kind=%v retryable=%v, want KindRateLimited retryable=true", busyAE.Kind, busyAE.Retryable)
	}

	// Canceled caller context fails immediately with KindCanceled.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, cancelErr := avatar.ProcessWithSemaphoreForTest(canceledCtx, validPNG, sem, time.Second)
	if cancelErr == nil {
		t.Fatal("expected canceled ctx to abort semaphore wait")
	}
	cancelAE := apperrtest.RequireCode(t, cancelErr, apperr.CodeRPCCanceled)
	if cancelAE.Kind != apperr.KindCanceled {
		t.Fatalf("cancel error kind = %v, want KindCanceled", cancelAE.Kind)
	}
}

func assertValid256WebP(t *testing.T, raw []byte) {
	t.Helper()
	if ct := http.DetectContentType(raw); ct != "image/webp" {
		t.Fatalf("output DetectContentType = %q, want image/webp", ct)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeConfig(output): %v", err)
	}
	if format != "webp" || cfg.Width != avatar.OutputSize || cfg.Height != avatar.OutputSize {
		t.Fatalf("output image = %s %dx%d, want webp %dx%d", format, cfg.Width, cfg.Height, avatar.OutputSize, avatar.OutputSize)
	}
}

func makeSolidImage(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, makeSolidImage(w, h, color.RGBA{R: 12, G: 34, B: 56, A: 255})); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// makeFakePNGHeader creates a syntactically valid PNG signature + IHDR chunk declaring arbitrary dimensions
// to test that image.DecodeConfig rejects decompression bombs before image.Decode allocates pixel buffers.
func makeFakePNGHeader(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	writePNGChunk(&buf, "IHDR", ihdr[:])
	writePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func injectPNGTextChunk(src []byte, keyword, text string) []byte {
	// Insert a tEXt chunk immediately before the final 12-byte IEND chunk.
	const iendLen = 12
	var out bytes.Buffer
	out.Write(src[:len(src)-iendLen])
	payload := append([]byte(keyword), 0)
	payload = append(payload, []byte(text)...)
	writePNGChunk(&out, "tEXt", payload)
	out.Write(src[len(src)-iendLen:])
	return out.Bytes()
}

func writePNGChunk(w *bytes.Buffer, chunkType string, data []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	w.Write(lenBuf[:])
	w.WriteString(chunkType)
	w.Write(data)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(chunkType))
	_, _ = crc.Write(data)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	w.Write(crcBuf[:])
}

func injectJPEGExif(src []byte, secret string) []byte {
	// Insert an APP1 Exif marker right after the 2-byte SOI marker (0xFF 0xD8).
	payload := append([]byte("Exif\x00\x00"), []byte(secret)...)
	var out bytes.Buffer
	out.Write(src[:2])
	out.Write([]byte{0xFF, 0xE1})
	var segLen [2]byte
	binary.BigEndian.PutUint16(segLen[:], uint16(len(payload)+2))
	out.Write(segLen[:])
	out.Write(payload)
	out.Write(src[2:])
	return out.Bytes()
}

func TestProcessJPEGExifOrientationAnd16BitByteBudget(t *testing.T) {
	t.Parallel()

	// Build a 40x40 upright image with 4 distinct quadrant colors:
	// TL = Red, TR = Green, BL = Blue, BR = Yellow.
	red := color.RGBA{R: 230, G: 20, B: 20, A: 255}
	green := color.RGBA{R: 20, G: 220, B: 20, A: 255}
	blue := color.RGBA{R: 20, G: 40, B: 230, A: 255}
	yellow := color.RGBA{R: 235, G: 225, B: 20, A: 255}
	upright := makeQuadrantImage(40, red, green, blue, yellow)

	for _, littleEndian := range []bool{true, false} {
		for orient := uint16(1); orient <= 8; orient++ {
			stored := inverseOrientImage(upright, int(orient))
			var jpgBuf bytes.Buffer
			if err := jpeg.Encode(&jpgBuf, stored, &jpeg.Options{Quality: 98}); err != nil {
				t.Fatalf("jpeg.Encode orient=%d: %v", orient, err)
			}
			withExif := injectJPEGExifOrientation(jpgBuf.Bytes(), orient, littleEndian)
			outWebP, err := avatar.Process(withExif)
			if err != nil {
				t.Fatalf("Process(orient=%d, le=%v) failed: %v", orient, littleEndian, err)
			}
			assertValid256WebP(t, outWebP)
			decoded, err := webp.Decode(bytes.NewReader(outWebP))
			if err != nil {
				t.Fatalf("webp.Decode(orient=%d): %v", orient, err)
			}
			assertPixelApprox(t, decoded, 32, 32, red, orient, littleEndian)
			assertPixelApprox(t, decoded, 224, 32, green, orient, littleEndian)
			assertPixelApprox(t, decoded, 32, 224, blue, orient, littleEndian)
			assertPixelApprox(t, decoded, 224, 224, yellow, orient, littleEndian)
		}
	}

	// Malformed EXIF IFD0 offsets that would overflow signed 32-bit int arithmetic must safely fall back to orientation 1.
	var baseJPEGBuf bytes.Buffer
	if err := jpeg.Encode(&baseJPEGBuf, upright, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg.Encode(base): %v", err)
	}
	for _, badIFDOff := range []uint32{0x7FFFFFFF, 0xFFFFFFFF} {
		for _, littleEndian := range []bool{false, true} {
			malformedJPEG := injectJPEGExifMalformedIFDOffset(baseJPEGBuf.Bytes(), badIFDOff, littleEndian)
			outWebP, err := avatar.Process(malformedJPEG)
			if err != nil {
				t.Fatalf("Process(malformed IFD0=0x%x le=%v) failed: %v", badIFDOff, littleEndian, err)
			}
			decoded, err := webp.Decode(bytes.NewReader(outWebP))
			if err != nil {
				t.Fatalf("webp.Decode(malformed IFD0=0x%x): %v", badIFDOff, err)
			}
			assertPixelApprox(t, decoded, 32, 32, red, 1, littleEndian)
			assertPixelApprox(t, decoded, 224, 224, yellow, 1, littleEndian)
		}
	}

	// 16-bit RGBA 4096x4096 PNG = 128 MiB decoded (> 64 MiB MaxDecodedBytes) MUST be rejected before decode.
	if _, err := avatar.Process(makeFakePNGHeaderWithBitDepth(4096, 4096, 16, 6)); err == nil {
		t.Fatal("expected 16-bit 4096x4096 RGBA PNG to be rejected by decoded byte budget")
	} else {
		_ = apperrtest.RequireCode(t, err, public.CodeAvatarInvalidImage)
	}
}

func TestProcessExact256FastPathPreservesCrispPixels(t *testing.T) {
	t.Parallel()

	// Build a 256x256 geometric pattern with sharp 1px transitions (vertical stripes,
	// checkerboard, and opaque/transparent stripes) that compresses smaller as lossless VP8L.
	img := image.NewRGBA(image.Rect(0, 0, avatar.OutputSize, avatar.OutputSize))
	red := color.RGBA{R: 230, G: 20, B: 20, A: 255}
	blue := color.RGBA{R: 20, G: 40, B: 230, A: 255}
	black := color.RGBA{R: 0, G: 0, B: 0, A: 255}
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	clearPx := color.RGBA{R: 0, G: 0, B: 0, A: 0}
	green := color.RGBA{R: 16, G: 200, B: 64, A: 255}

	for y := range avatar.OutputSize {
		for x := range avatar.OutputSize {
			switch {
			case y < 128:
				if x%2 == 0 {
					img.SetRGBA(x, y, red)
				} else {
					img.SetRGBA(x, y, blue)
				}
			case x < 128:
				if (x+y)%2 == 0 {
					img.SetRGBA(x, y, black)
				} else {
					img.SetRGBA(x, y, white)
				}
			default:
				if y%2 == 0 {
					img.SetRGBA(x, y, green)
				} else {
					img.SetRGBA(x, y, clearPx)
				}
			}
		}
	}

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	outWebP, err := avatar.Process(pngBuf.Bytes())
	if err != nil {
		t.Fatalf("Process(256x256 crisp PNG) failed: %v", err)
	}
	assertValid256WebP(t, outWebP)
	if !bytes.Contains(outWebP[:16], []byte("VP8L")) {
		t.Fatalf("crisp 256x256 avatar chunk = %q, want lossless VP8L", outWebP[12:16])
	}
	decoded, err := webp.Decode(bytes.NewReader(outWebP))
	if err != nil {
		t.Fatalf("webp.Decode: %v", err)
	}
	for y := range avatar.OutputSize {
		for x := range avatar.OutputSize {
			want := img.RGBAAt(x, y)
			got, _ := color.RGBAModel.Convert(decoded.At(x, y)).(color.RGBA)
			if got != want {
				t.Fatalf("256x256 fast path pixel(%d,%d) = %v, want exact %v", x, y, got, want)
			}
		}
	}

	// Verify exact 256x256 input with EXIF orientation 6 still runs applyOrientationRGBA cleanly without blur.
	stored := inverseOrientImage(img, 6)
	var rotatedWebP bytes.Buffer
	if encodeErr := webp.Encode(&rotatedWebP, stored, &webp.Options{
		Lossless: true,
		Metadata: &webp.Metadata{EXIF: buildTIFFOrientation(6, true)},
	}); encodeErr != nil {
		t.Fatalf("webp.Encode(256x256 orient=6): %v", encodeErr)
	}
	rotatedOut, err := avatar.Process(rotatedWebP.Bytes())
	if err != nil {
		t.Fatalf("Process(256x256 rotated WebP) failed: %v", err)
	}
	assertValid256WebP(t, rotatedOut)
	rotatedDecoded, err := webp.Decode(bytes.NewReader(rotatedOut))
	if err != nil {
		t.Fatalf("webp.Decode(rotatedOut): %v", err)
	}
	for y := range avatar.OutputSize {
		for x := range avatar.OutputSize {
			want := img.RGBAAt(x, y)
			got, _ := color.RGBAModel.Convert(rotatedDecoded.At(x, y)).(color.RGBA)
			if got != want {
				t.Fatalf("256x256 rotated fast path pixel(%d,%d) = %v, want exact %v", x, y, got, want)
			}
		}
	}
}

func TestProcessWebPExifOrientationAndMalformedFallback(t *testing.T) {
	t.Parallel()

	red := color.RGBA{R: 230, G: 20, B: 20, A: 255}
	green := color.RGBA{R: 20, G: 220, B: 20, A: 255}
	blue := color.RGBA{R: 20, G: 40, B: 230, A: 255}
	yellow := color.RGBA{R: 235, G: 225, B: 20, A: 255}
	upright := makeQuadrantImage(40, red, green, blue, yellow)

	// Verify all EXIF orientations 1..8 (including 3 and 6) in both little-endian and big-endian TIFF chunks,
	// and verify output WebP strips EXIF metadata completely.
	for _, littleEndian := range []bool{true, false} {
		for orient := uint16(1); orient <= 8; orient++ {
			stored := inverseOrientImage(upright, int(orient))
			var webpBuf bytes.Buffer
			if err := webp.Encode(&webpBuf, stored, &webp.Options{
				Lossless: true,
				Metadata: &webp.Metadata{EXIF: buildTIFFOrientation(orient, littleEndian)},
			}); err != nil {
				t.Fatalf("webp.Encode(orient=%d, le=%v): %v", orient, littleEndian, err)
			}
			outWebP, err := avatar.Process(webpBuf.Bytes())
			if err != nil {
				t.Fatalf("Process(WebP orient=%d, le=%v) failed: %v", orient, littleEndian, err)
			}
			assertValid256WebP(t, outWebP)
			if meta, metaErr := webp.DecodeMetadata(bytes.NewReader(outWebP)); metaErr != nil {
				t.Fatalf("webp.DecodeMetadata(outWebP): %v", metaErr)
			} else if meta != nil && len(meta.EXIF) > 0 {
				t.Fatalf("Process(WebP orient=%d) failed to strip EXIF metadata (%d bytes)", orient, len(meta.EXIF))
			}
			decoded, err := webp.Decode(bytes.NewReader(outWebP))
			if err != nil {
				t.Fatalf("webp.Decode(orient=%d): %v", orient, err)
			}
			assertPixelApprox(t, decoded, 32, 32, red, orient, littleEndian)
			assertPixelApprox(t, decoded, 224, 32, green, orient, littleEndian)
			assertPixelApprox(t, decoded, 32, 224, blue, orient, littleEndian)
			assertPixelApprox(t, decoded, 224, 224, yellow, orient, littleEndian)
		}
	}

	// Encoders that prepend JPEG's "Exif\x00\x00" header inside a WebP EXIF chunk are also oriented cleanly.
	var prefixedBuf bytes.Buffer
	if err := webp.Encode(&prefixedBuf, inverseOrientImage(upright, 6), &webp.Options{
		Lossless: true,
		Metadata: &webp.Metadata{EXIF: append([]byte("Exif\x00\x00"), buildTIFFOrientation(6, false)...)},
	}); err != nil {
		t.Fatalf("webp.Encode(prefixed EXIF): %v", err)
	}
	prefixedDecoded := processAndDecode(t, prefixedBuf.Bytes())
	assertPixelApprox(t, prefixedDecoded, 32, 32, red, 6, false)
	assertPixelApprox(t, prefixedDecoded, 224, 32, green, 6, false)
	assertPixelApprox(t, prefixedDecoded, 32, 224, blue, 6, false)
	assertPixelApprox(t, prefixedDecoded, 224, 224, yellow, 6, false)

	// Malformed or out-of-range WebP EXIF chunks must fall back cleanly to orientation 1.
	malformedChunks := [][]byte{
		[]byte("not-a-tiff-header"),
		[]byte("II*\x00"),
		buildMalformedTIFFIFDOffset(0x7FFFFFFF, false),
		buildMalformedTIFFIFDOffset(0xFFFFFFFF, true),
		buildTIFFOrientation(99, true),
	}
	for i, badEXIF := range malformedChunks {
		var badBuf bytes.Buffer
		if err := webp.Encode(&badBuf, upright, &webp.Options{
			Lossless: true,
			Metadata: &webp.Metadata{EXIF: badEXIF},
		}); err != nil {
			t.Fatalf("webp.Encode(malformed[%d]): %v", i, err)
		}
		decoded := processAndDecode(t, badBuf.Bytes())
		assertPixelApprox(t, decoded, 32, 32, red, 1, false)
		assertPixelApprox(t, decoded, 224, 224, yellow, 1, false)
	}
}

func TestStorePutHeadDeleteSanitizationAndRealStorageSeam(t *testing.T) {
	t.Parallel()

	objs := newFakeObjectStorage()
	st := avatar.NewStore(objs, nil)
	key, err := st.NewUserKey(public.NewUserID())
	if err != nil {
		t.Fatalf("NewUserKey: %v", err)
	}
	validPNG := encodeTestPNG(t, 24, 24)

	// Put sanitizes storage.CodeAccessDenied into retryable 503 CodeStoreFailed (never 403 PermissionDenied).
	objs.putErr = apperr.New(apperr.KindPermissionDenied, storage.CodeAccessDenied, "s3 put access denied")
	putErr := st.Put(t.Context(), key, validPNG)
	objs.putErr = nil
	if putErr == nil {
		t.Fatal("expected Put to fail on storage access denied")
	}
	putAE := apperrtest.RequireCode(t, putErr, public.CodeStoreFailed)
	if putAE.Kind != apperr.KindDependency || !putAE.Retryable || strings.Contains(putErr.Error(), "access_denied") {
		t.Fatalf("Put(access_denied) = %+v, want retryable KindDependency without storage detail", putAE)
	}

	// Head sanitizes access_denied and maps missing key to CodeAvatarNotFound.
	objs.headErr = apperr.New(apperr.KindPermissionDenied, storage.CodeAccessDenied, "s3 head access denied")
	_, headErr := st.Head(t.Context(), key)
	objs.headErr = nil
	headAE := apperrtest.RequireCode(t, headErr, public.CodeStoreFailed)
	if headAE.Kind != apperr.KindDependency || !headAE.Retryable {
		t.Fatalf("Head(access_denied) = %+v, want retryable KindDependency", headAE)
	}
	_, notFoundErr := st.Head(t.Context(), key)
	_ = apperrtest.RequireCode(t, notFoundErr, public.CodeAvatarNotFound)

	// Delete is idempotent for missing keys and propagates transient failures for background retry.
	if delMissingErr := st.Delete(t.Context(), key); delMissingErr != nil {
		t.Fatalf("Delete(missing) = %v, want nil", delMissingErr)
	}
	objs.deleteErr = apperr.New(apperr.KindDependency, storage.CodeUpstreamFailed, "s3 transient outage")
	if delTransientErr := st.Delete(t.Context(), key); delTransientErr == nil {
		t.Fatal("expected Delete to return transient storage error for retry")
	}
	objs.deleteErr = nil

	// Put stamps immutable Cache-Control and inline Content-Disposition metadata onto PutObjectInput.
	if fakePutErr := st.Put(t.Context(), key, validPNG); fakePutErr != nil {
		t.Fatalf("Put(fake): %v", fakePutErr)
	}
	if objs.lastPutInput.CacheControl != avatar.CacheControlImmutable {
		t.Fatalf("Put CacheControl = %q, want %q", objs.lastPutInput.CacheControl, avatar.CacheControlImmutable)
	}
	if objs.lastPutInput.ContentDisposition != avatar.ContentDispositionInline {
		t.Fatalf("Put ContentDisposition = %q, want %q", objs.lastPutInput.ContentDisposition, avatar.ContentDispositionInline)
	}
	if fakeDelErr := st.Delete(t.Context(), key); fakeDelErr != nil {
		t.Fatalf("Delete(fake): %v", fakeDelErr)
	}

	// Real storage.Client + httptest.Server seam test (200 Put/Head/Get/Delete with CDN metadata headers, 403 -> 503, 404 -> NotFound/nil).
	var mu sync.Mutex
	stored := make(map[string][]byte)
	var observedPutCacheControl, observedPutContentDisposition string
	forceStatus := 0
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		statusOverride := forceStatus
		mu.Unlock()
		if statusOverride != 0 {
			w.WriteHeader(statusOverride)
			return
		}
		objKey := strings.TrimPrefix(r.URL.Path, "/avatars/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			stored[objKey] = body
			observedPutCacheControl = r.Header.Get("Cache-Control")
			observedPutContentDisposition = r.Header.Get("Content-Disposition")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			mu.Lock()
			data, ok := stored[objKey]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", avatar.OutputContentType)
			w.Header().Set("Content-Length", itoaInt(len(data)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			data, ok := stored[objKey]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", avatar.OutputContentType)
			w.Header().Set("Content-Length", itoaInt(len(data)))
			_, _ = w.Write(data)
		case http.MethodDelete:
			mu.Lock()
			delete(stored, objKey)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s3Server.Close)

	realClient, err := storage.New(storage.Config{
		Endpoint:        s3Server.URL,
		Bucket:          "avatars",
		Region:          "us-east-1",
		AccessKeyID:     "test-ak",
		SecretAccessKey: config.NewSecret("test-sk"),
		UsePathStyle:    true,
	}.Resolve())
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	realStore := avatar.NewStore(realClient, nil)

	if putErr := realStore.Put(t.Context(), key, validPNG); putErr != nil {
		t.Fatalf("realStore.Put: %v", putErr)
	}
	mu.Lock()
	gotCC, gotCD := observedPutCacheControl, observedPutContentDisposition
	mu.Unlock()
	if gotCC != avatar.CacheControlImmutable {
		t.Fatalf("S3 PUT Cache-Control = %q, want %q", gotCC, avatar.CacheControlImmutable)
	}
	if gotCD != avatar.ContentDispositionInline {
		t.Fatalf("S3 PUT Content-Disposition = %q, want %q", gotCD, avatar.ContentDispositionInline)
	}
	headLen, err := realStore.Head(t.Context(), key)
	if err != nil || headLen != int64(len(validPNG)) {
		t.Fatalf("realStore.Head = (%d, %v), want (%d, nil)", headLen, err, len(validPNG))
	}
	rc, openLen, err := realStore.Open(t.Context(), key)
	if err != nil {
		t.Fatalf("realStore.Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if openLen != int64(len(validPNG)) || !bytes.Equal(got, validPNG) {
		t.Fatalf("realStore.Open mismatch: len=%d bytes=%d", openLen, len(got))
	}

	mu.Lock()
	forceStatus = http.StatusForbidden
	mu.Unlock()
	_ = apperrtest.RequireCode(t, realStore.Put(t.Context(), key, validPNG), public.CodeStoreFailed)
	_, err = realStore.Head(t.Context(), key)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	_, _, err = realStore.Open(t.Context(), key)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)

	mu.Lock()
	forceStatus = 0
	mu.Unlock()
	if delErr := realStore.Delete(t.Context(), key); delErr != nil {
		t.Fatalf("realStore.Delete: %v", delErr)
	}
	_, err = realStore.Head(t.Context(), key)
	_ = apperrtest.RequireCode(t, err, public.CodeAvatarNotFound)

	// Real *storage.LocalStore round-trip upload/head/open/delete seam test.
	localBackend, closeLocalBackend, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("storage.NewStore(local): %v", err)
	}
	t.Cleanup(func() { _ = closeLocalBackend() })
	localAvatarStore := avatar.NewStore(localBackend, nil)
	localKey, err := localAvatarStore.NewTenantKey(public.NewTenantID())
	if err != nil {
		t.Fatalf("NewTenantKey: %v", err)
	}
	if localPutErr := localAvatarStore.Put(t.Context(), localKey, validPNG); localPutErr != nil {
		t.Fatalf("localAvatarStore.Put: %v", localPutErr)
	}
	localHeadLen, err := localAvatarStore.Head(t.Context(), localKey)
	if err != nil || localHeadLen != int64(len(validPNG)) {
		t.Fatalf("localAvatarStore.Head = (%d, %v), want (%d, nil)", localHeadLen, err, len(validPNG))
	}
	localRC, localOpenLen, err := localAvatarStore.Open(t.Context(), localKey)
	if err != nil {
		t.Fatalf("localAvatarStore.Open: %v", err)
	}
	localGot, _ := io.ReadAll(localRC)
	_ = localRC.Close()
	if localOpenLen != int64(len(validPNG)) || !bytes.Equal(localGot, validPNG) {
		t.Fatalf("localAvatarStore.Open mismatch: len=%d bytes=%d", localOpenLen, len(localGot))
	}
	if localDelErr := localAvatarStore.Delete(t.Context(), localKey); localDelErr != nil {
		t.Fatalf("localAvatarStore.Delete: %v", localDelErr)
	}
	// Second delete is idempotent.
	if localDel2Err := localAvatarStore.Delete(t.Context(), localKey); localDel2Err != nil {
		t.Fatalf("localAvatarStore.Delete(second): %v", localDel2Err)
	}
	_, err = localAvatarStore.Head(t.Context(), localKey)
	_ = apperrtest.RequireCode(t, err, public.CodeAvatarNotFound)
}

func TestIngestStripsRefererAndSuppressesOTelQueryLeak(t *testing.T) {
	// Not t.Parallel() because this test checks the global OTel TracerProvider.
	objs := newFakeObjectStorage()
	validPNG := encodeTestPNG(t, 24, 24)
	var observedReferer string
	customStore := avatar.NewStore(objs, nil, avatar.WithIngestHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/signed":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://cdn2.example.test/final.png"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "/final.png":
				observedReferer = r.Header.Get("Referer")
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body:          io.NopCloser(bytes.NewReader(validPNG)),
					ContentLength: int64(len(validPNG)),
					Request:       r,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
			}
		}),
	}))
	if _, err := customStore.FetchAndProcess(t.Context(), "https://cdn1.example.test/signed?token=SUPER_SECRET_REFERER"); err != nil {
		t.Fatalf("FetchAndProcess redirect failed: %v", err)
	}
	if observedReferer != "" {
		t.Fatalf("redirected request leaked Referer header: %q", observedReferer)
	}

	// Default ingest client must not emit spans with signed query parameters into the global TracerProvider.
	prov := telemetrytest.NewProviders(t)
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(prov.TracerProvider)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	defaultStore := avatar.NewStore(objs, nil)
	_, _ = defaultStore.FetchAndProcess(t.Context(), "https://127.0.0.1/avatar.png?token=OTEL_QUERY_SECRET")
	for _, sp := range prov.Spans() {
		for _, attr := range sp.Attributes {
			if strings.Contains(attr.Value.String(), "OTEL_QUERY_SECRET") {
				t.Fatalf("OTel span leaked signed avatar URL query in attribute %s=%q", attr.Key, attr.Value.String())
			}
		}
	}

	// Malformed URL with userinfo fails without leaking credentials.
	_, badErr := defaultStore.FetchAndProcess(t.Context(), "https://user:TOP_SECRET_PASS@bad\x7fhost/pic.png")
	if badErr == nil || strings.Contains(badErr.Error(), "TOP_SECRET_PASS") {
		t.Fatalf("expected malformed URL error without credential leak, got %v", badErr)
	}
}

func makeQuadrantImage(size int, tl, tr, bl, br color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	half := size / 2
	for y := range size {
		for x := range size {
			switch {
			case x < half && y < half:
				img.SetRGBA(x, y, tl)
			case x >= half && y < half:
				img.SetRGBA(x, y, tr)
			case x < half && y >= half:
				img.SetRGBA(x, y, bl)
			default:
				img.SetRGBA(x, y, br)
			}
		}
	}
	return img
}

func inverseOrientImage(upright *image.RGBA, orientation int) *image.RGBA {
	w, h := upright.Bounds().Dx(), upright.Bounds().Dy()
	// Forward orientation maps stored(sx, sy) -> upright(ux, uy):
	// 1: (x, y)            2: (w-1-x, y)         3: (w-1-x, h-1-y)    4: (x, h-1-y)
	// 5: (y, x)            6: (h-1-y, x)         7: (h-1-y, w-1-x)    8: (y, w-1-x)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for sy := range h {
		for sx := range w {
			var ux, uy int
			switch orientation {
			case 1:
				ux, uy = sx, sy
			case 2:
				ux, uy = w-1-sx, sy
			case 3:
				ux, uy = w-1-sx, h-1-sy
			case 4:
				ux, uy = sx, h-1-sy
			case 5:
				ux, uy = sy, sx
			case 6:
				ux, uy = h-1-sy, sx
			case 7:
				ux, uy = h-1-sy, w-1-sx
			case 8:
				ux, uy = sy, w-1-sx
			}
			dst.SetRGBA(sx, sy, upright.RGBAAt(ux, uy))
		}
	}
	return dst
}

func buildTIFFOrientation(orientation uint16, littleEndian bool) []byte {
	var bo binary.ByteOrder = binary.BigEndian
	orderMark := []byte{'M', 'M'}
	if littleEndian {
		bo = binary.LittleEndian
		orderMark = []byte{'I', 'I'}
	}
	var tiff bytes.Buffer
	tiff.Write(orderMark)
	_ = binary.Write(&tiff, bo, uint16(42))
	_ = binary.Write(&tiff, bo, uint32(8)) // IFD0 offset
	_ = binary.Write(&tiff, bo, uint16(1)) // 1 entry
	_ = binary.Write(&tiff, bo, uint16(0x0112))
	_ = binary.Write(&tiff, bo, uint16(3)) // SHORT
	_ = binary.Write(&tiff, bo, uint32(1)) // count = 1
	_ = binary.Write(&tiff, bo, orientation)
	_ = binary.Write(&tiff, bo, uint16(0)) // padding
	_ = binary.Write(&tiff, bo, uint32(0)) // next IFD
	return tiff.Bytes()
}

func buildMalformedTIFFIFDOffset(ifdOff uint32, littleEndian bool) []byte {
	var bo binary.ByteOrder = binary.BigEndian
	orderMark := []byte{'M', 'M'}
	if littleEndian {
		bo = binary.LittleEndian
		orderMark = []byte{'I', 'I'}
	}
	var tiff bytes.Buffer
	tiff.Write(orderMark)
	_ = binary.Write(&tiff, bo, uint16(42))
	_ = binary.Write(&tiff, bo, ifdOff)
	return tiff.Bytes()
}

func injectJPEGExifOrientation(src []byte, orientation uint16, littleEndian bool) []byte {
	payload := append([]byte("Exif\x00\x00"), buildTIFFOrientation(orientation, littleEndian)...)
	var out bytes.Buffer
	out.Write(src[:2])
	out.Write([]byte{0xFF, 0xE1})
	var segLen [2]byte
	binary.BigEndian.PutUint16(segLen[:], uint16(len(payload)+2))
	out.Write(segLen[:])
	out.Write(payload)
	out.Write(src[2:])
	return out.Bytes()
}

func injectJPEGExifMalformedIFDOffset(src []byte, ifdOff uint32, littleEndian bool) []byte {
	payload := append([]byte("Exif\x00\x00"), buildMalformedTIFFIFDOffset(ifdOff, littleEndian)...)
	var out bytes.Buffer
	out.Write(src[:2])
	out.Write([]byte{0xFF, 0xE1})
	var segLen [2]byte
	binary.BigEndian.PutUint16(segLen[:], uint16(len(payload)+2))
	out.Write(segLen[:])
	out.Write(payload)
	out.Write(src[2:])
	return out.Bytes()
}

func assertPixelApprox(t *testing.T, img image.Image, x, y int, want color.RGBA, orient uint16, le bool) {
	t.Helper()
	r, g, b, _ := img.At(x, y).RGBA()
	gotR, gotG, gotB := int(r>>8), int(g>>8), int(b>>8)
	diff := absInt(gotR-int(want.R)) + absInt(gotG-int(want.G)) + absInt(gotB-int(want.B))
	if diff > 90 {
		t.Fatalf("orient=%d le=%v pixel(%d,%d) = (%d,%d,%d), want ~(%d,%d,%d)",
			orient, le, x, y, gotR, gotG, gotB, want.R, want.G, want.B)
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func makeFakePNGHeaderWithBitDepth(width, height uint32, bitDepth, colorType byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = bitDepth
	ihdr[9] = colorType
	writePNGChunk(&buf, "IHDR", ihdr[:])
	writePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func itoaInt(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
