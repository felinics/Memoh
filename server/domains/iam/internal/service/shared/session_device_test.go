package shared

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestDetectNewDeviceLoginLogic(t *testing.T) {
	t.Parallel()

	chromeMac126 := authctx.SummarizeUserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36")
	chromeMac131 := authctx.SummarizeUserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	firefoxMac := authctx.SummarizeUserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:128.0) Gecko/20100101 Firefox/128.0")
	subnetA := authctx.MaskIP("203.0.113.10")
	subnetB := authctx.MaskIP("198.51.100.42")

	// 1. First-ever login with no prior sessions produces no new-device alert.
	if fp, isNew := detectNewDeviceLogin(nil, chromeMac126, subnetA); isNew || fp != "" {
		t.Fatalf("first-ever login = (%q, %v), want (\"\", false)", fp, isNew)
	}

	prior := []store.SessionDeviceSnapshot{{UserAgentSummary: chromeMac126, IPMasked: subnetA}}

	// 2. Updated Chrome version on same /24 subnet is recognized as the same device.
	if _, isNew := detectNewDeviceLogin(prior, chromeMac131, authctx.MaskIP("203.0.113.99")); isNew {
		t.Fatal("same device family and /24 subnet must not trigger new-device alert")
	}

	// 3. Different browser on same /24 subnet triggers new-device alert.
	if fp, isNew := detectNewDeviceLogin(prior, firefoxMac, subnetA); !isNew || fp != "Firefox on macOS" {
		t.Fatalf("different browser = (%q, %v), want (\"Firefox on macOS\", true)", fp, isNew)
	}

	// 4. Known browser on a new /24 subnet triggers new-device alert.
	if fp, isNew := detectNewDeviceLogin(prior, chromeMac131, subnetB); !isNew || fp != "Chrome on macOS" {
		t.Fatalf("different subnet = (%q, %v), want (\"Chrome on macOS\", true)", fp, isNew)
	}
}
