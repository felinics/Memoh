package clikit_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	dottedHost  = "\u0130\u00fc.example.test"
	dottedASCII = "xn--i-eha28m.example.test"
	plainHost   = "i\u00fc.example.test"
)

func TestIDNACredentialOrigins(t *testing.T) {
	t.Parallel()
	// U+0130 maps to i plus a combining dot in IDNA, not a plain i.
	for _, tc := range []struct{ host, want string }{
		{dottedHost, dottedASCII},
		{strings.ToUpper(dottedASCII), dottedASCII},
		{plainHost, "xn--i-eha.example.test"},
	} {
		if got, ok := clikit.ServerOrigin("https://" + tc.host + ":443/api"); !ok || got != "https://"+tc.want {
			t.Fatalf("origin for %q: %q, valid=%t", tc.host, got, ok)
		}
	}
	cfg := &clikit.Config{Profiles: map[string]*clikit.Profile{
		"default": {Server: "https://" + plainHost + "/api"},
		"dotted":  {Server: "https://" + dottedASCII + "/api"},
	}}
	if got := clikit.ResolveLoginProfileName(cfg, "", "https://"+dottedHost+":443/api/"); got != "dotted" {
		t.Fatalf("expected the matching IDNA profile, got %q", got)
	}
	if got := clikit.ResolveLoginProfileName(cfg, "", "https://"+dottedHost+"/other"); got == "dotted" || got == "default" {
		t.Fatalf("different API path selected an existing login: %q", got)
	}
	for _, invalid := range []string{"\u200d.example.test", "xn--a-.example.test", "a..example.test", strings.Repeat("a", 64) + ".test"} {
		if got, ok := clikit.ServerOrigin("https://" + invalid); ok || got != "" {
			t.Fatalf("accepted an unreliable IDNA result for %q", invalid)
		}
	}
}

func TestCredentialOriginAndLoginProfilePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ server, want string }{
		{"HTTPS://API.example.test:0443/customer/", "https://api.example.test"},
		{"http://api.example.test:08080/other", "http://api.example.test:8080"},
		{"http://[0:0:0:0:0:0:0:1]:80", "http://[::1]"},
		{"http://MEMOH_API:80/v1", "http://memoh_api"},
		{"https://node_1.API.test:8443", "https://node_1.api.test:8443"},
	} {
		if got, ok := clikit.ServerOrigin(tc.server); !ok || got != tc.want {
			t.Fatalf("origin for %q: %q, valid=%t", tc.server, got, ok)
		}
	}
	for _, invalid := range []string{
		"https://example.test:", "https://example.test:0", "https://example.test:65536",
		"https://example.test?", "https://example.test#", "http://user@example.test", "ftp://example.test",
		"http://memoh_api..test", "http://memoh_api:0", "http://memoh_api:65536",
		"http://memoh_api.xn--a-", "http://xn--a_b.test", "http://memoh_api.\u00fc.test",
		"http://memoh_api!.test", "http://-memoh_api", "http://memoh_api-", "http://memoh_api:bad",
		"http://[memoh_api]", "http://memoh_api.xn--a", "http://memoh_\u00fc.test",
	} {
		if got, ok := clikit.ServerOrigin(invalid); ok || got != "" {
			t.Fatalf("invalid origin accepted: %q", invalid)
		}
	}
	cfg := &clikit.Config{Profiles: map[string]*clikit.Profile{
		"default": {Server: "https://example.test/first"},
		"second":  {Server: "https://example.test/second"},
	}}
	if got := clikit.ResolveLoginProfileName(cfg, "", "https://EXAMPLE.test:443/second/"); got != "second" {
		t.Fatalf("login selected %q instead of matching the API path", got)
	}
}
