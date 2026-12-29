package media

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"strings"
	"testing"
	"uuid"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestValidateAndProcessImage(t *testing.T) {
	t.Parallel()
	smallPNG := makeTestPNG(t, 64, 32)
	got, err := ValidateAndProcessImage(smallPNG, DetailHigh)
	if err != nil {
		t.Fatalf("small png: %v", err)
	}
	if got.MIMEType != "image/png" || got.Width != 64 || got.Height != 32 || got.Detail != DetailHigh {
		t.Fatalf("unexpected processed png: %+v", got)
	}

	gifBytes := makeTestGIF(t, 16, 16)
	gotGif, err := ValidateAndProcessImage(gifBytes, DetailHigh)
	if err != nil {
		t.Fatalf("gif: %v", err)
	}
	if gotGif.MIMEType != "image/png" || gotGif.Width != 16 || gotGif.Height != 16 {
		t.Fatalf("expected gif converted to png: %+v", gotGif)
	}

	largePNG := makeTestPNG(t, 2400, 1200)
	resized, err := ValidateAndProcessImage(largePNG, DetailHigh)
	if err != nil {
		t.Fatalf("large high: %v", err)
	}
	if resized.Width != PromptImageMaxDimension || resized.Height != 1024 {
		t.Fatalf("expected resize to 2048x1024, got %dx%d", resized.Width, resized.Height)
	}

	orig, err := ValidateAndProcessImage(largePNG, DetailOriginal)
	if err != nil {
		t.Fatalf("large original: %v", err)
	}
	if orig.Width != 2400 || orig.Height != 1200 || orig.Detail != DetailOriginal {
		t.Fatalf("expected original 2400x1200 preserved, got %+v", orig)
	}

	if _, err := ValidateAndProcessImage([]byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), DetailHigh); err == nil {
		t.Fatal("expected svg to be rejected")
	}
}

func TestValidateAttachmentBytesAndTenantKey(t *testing.T) {
	t.Parallel()
	pngBytes := makeTestPNG(t, 12, 12)
	att, err := ValidateAttachmentBytes("../secret/photo.png", "image/png", pngBytes)
	if err != nil {
		t.Fatalf("png attachment: %v", err)
	}
	if att.Kind != KindImage || att.Name != "photo.png" || att.MIMEType != "image/png" {
		t.Fatalf("unexpected attachment: %+v", att)
	}

	pdfAtt, err := ValidateAttachmentBytes("report.pdf", "application/pdf", []byte("%PDF-1.7\nhello"))
	if err != nil || pdfAtt.Kind != KindFile || pdfAtt.MIMEType != "application/pdf" {
		t.Fatalf("pdf attachment: %+v, %v", pdfAtt, err)
	}

	txtAtt, err := ValidateAttachmentBytes("notes.md", "text/markdown", []byte("# hello"))
	if err != nil || txtAtt.Kind != KindFile || txtAtt.MIMEType != "text/markdown" {
		t.Fatalf("markdown attachment: %+v, %v", txtAtt, err)
	}

	if _, htmlErr := ValidateAttachmentBytes("evil.html", "text/plain", []byte("<html><script>alert(1)</script></html>")); htmlErr == nil {
		t.Fatal("expected html disguised as text/plain to be rejected")
	}

	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	key, err := NewStorageKey(tenantA, ScopeChat, "image/png")
	if err != nil || !strings.HasPrefix(key, "tenants/"+tenantA.String()+"/chat/") {
		t.Fatalf("unexpected storage key: %q, %v", key, err)
	}
	if _, _, _, keyErr := ValidateTenantKey(tenantA, key); keyErr != nil {
		t.Fatalf("valid tenant key rejected: %v", keyErr)
	}
	if _, _, _, keyErr := ValidateTenantKey(tenantB, key); keyErr == nil {
		t.Fatal("cross-tenant storage key must be rejected")
	}
	if _, _, _, keyErr := ValidateTenantKey(tenantA, "tenants/"+tenantA.String()+"/chat/../other.png"); keyErr == nil {
		t.Fatal("path traversal storage key must be rejected")
	}
}
