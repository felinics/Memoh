package clientdist

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type testReleaseFixture struct {
	version  string
	channel  string
	manifest []byte
}

func newTestReleaseFixture(t *testing.T, version string) testReleaseFixture {
	t.Helper()
	channel, rel, err := ValidateVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	artifacts := make(map[string]Artifact, canonicalPlatformCount)
	for _, plat := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"} {
		name, _ := binaryArtifactFile(version, plat)
		artifacts[plat] = Artifact{File: name, Size: 100, SHA256: digest}
	}
	posixFile, _ := installerArtifactFile(version, installPOSIXName)
	psFile, _ := installerArtifactFile(version, installPSName)
	m := Manifest{
		Schema:        SchemaVersion,
		Product:       ProductName,
		Channel:       channel,
		Version:       version,
		ClientRelease: strconv.FormatUint(rel, 10),
		Commit:        strings.Repeat("b", 40),
		Artifacts:     artifacts,
		Installers: Installers{
			POSIX:      Artifact{File: posixFile, Size: 42, SHA256: strings.Repeat("c", 64)},
			PowerShell: Artifact{File: psFile, Size: 43, SHA256: strings.Repeat("d", 64)},
		},
	}
	rawManifest, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return testReleaseFixture{
		version:  version,
		channel:  channel,
		manifest: rawManifest,
	}
}

func TestNormalizeBaseURLAndURLs(t *testing.T) {
	for raw, want := range map[string]string{
		"https://CDN.Example.COM/cli/": "https://cdn.example.com/cli",
		"https://example.com:8443/":    "https://example.com:8443",
		"http://127.0.0.1:8080/cli/":   "http://127.0.0.1:8080/cli",
		"http://localhost:9000":        "http://localhost:9000",
		"http://[::1]:8080/":           "http://[::1]:8080",
	} {
		got, err := NormalizeBaseURL(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeBaseURL(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	for _, bad := range []string{
		"",
		"http://example.com/cli",
		"ftp://example.com/cli",
		"https://user:pass@example.com/cli",
		"https://example.com/cli?x=1",
		"https://example.com/cli#frag",
		"https://example.com/cli/../other",
		"https://example.com/cli//v1",
		"https://example.com/cli/%2e%2e",
		"https://example.com:0/cli",
		"https://example.com:65536/cli",
		"https://example.com/\ncli",
	} {
		if _, err := NormalizeBaseURL(bad); err == nil {
			t.Errorf("NormalizeBaseURL(%q) accepted invalid URL", bad)
		}
	}
	for _, tc := range []struct {
		base, version, rel, want string
	}{
		{"https://example.com/cli/", "2.3.4", "linux-amd64/memoh", "https://example.com/cli/memoh-2.3.4-linux-amd64"},
		{"https://example.com/cli", "2.3.4", "windows-amd64/memoh.exe", "https://example.com/cli/memoh-2.3.4-windows-amd64.exe"},
		{"https://snap.example.com/cli", "0.0.1-SNAPSHOT.1", "darwin-arm64/memoh", "https://snap.example.com/cli/memoh-0.0.1-SNAPSHOT.1-darwin-arm64"},
		{"https://example.com/cli", "2.3.4", "install.sh", "https://example.com/cli/install-2.3.4.sh"},
		{"https://example.com/cli", "2.3.4", "install.ps1", "https://example.com/cli/install-2.3.4.ps1"},
	} {
		got, err := ReleaseURL(tc.base, tc.version, tc.rel)
		if err != nil || got != tc.want {
			t.Errorf("ReleaseURL(%q, %q, %q) = (%q, %v), want %q", tc.base, tc.version, tc.rel, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"../latest.json",
		"latest.json",
		"manifest.json",
		"manifest.sig",
		"linux-amd64/memoh.exe",
		"windows-amd64/memoh",
		"unknown/memoh",
		"install.bat",
		"v1/releases/2.3.4/linux-amd64/memoh",
		"v1/channels/stable.json",
		"memoh-2.3.4-linux-amd64",
		"install-2.3.4.sh",
	} {
		if _, err := ReleaseURL("https://example.com/cli", "2.3.4", bad); err == nil {
			t.Errorf("ReleaseURL accepted unsafe path %q", bad)
		}
	}
	got, err := LatestURL("https://example.com/cli/")
	if err != nil || got != "https://example.com/cli/latest.json" {
		t.Errorf("LatestURL() = (%q, %v), want latest.json URL", got, err)
	}
	if _, err := LatestURL("http://example.com/cli"); err == nil {
		t.Fatal("LatestURL accepted non-loopback HTTP base URL")
	}
}

func TestValidateVersionAndPlatforms(t *testing.T) {
	ch, rel, err := ValidateVersion("2.3.4")
	if err != nil || ch != ChannelStable || rel != 2_000_003_000_004 {
		t.Fatalf("ValidateVersion(2.3.4) = (%q, %d, %v)", ch, rel, err)
	}
	ch, rel, err = ValidateVersion("0.0.1-SNAPSHOT.1")
	if err != nil || ch != ChannelSnapshot || rel != 0 {
		t.Fatalf("ValidateVersion(prerelease) = (%q, %d, %v)", ch, rel, err)
	}
	for _, bad := range []string{"", "0.0.0", "01.2.3", "1.2.3+build.1", "1.2.3-", "1.2.3-01", "1000000.0.0", "v1.2.3"} {
		if _, _, err := ValidateVersion(bad); err == nil {
			t.Errorf("ValidateVersion(%q) accepted invalid version", bad)
		}
	}
	for _, plat := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"} {
		if !IsValidPlatform(plat) {
			t.Errorf("expected valid platform %q", plat)
		}
	}
	if IsValidPlatform("freebsd-amd64") {
		t.Fatal("unexpected valid platform")
	}
}

func TestSupportsSessionOnlyEnrollment(t *testing.T) {
	t.Parallel()
	for _, version := range []string{
		"", "v0.0.3", "0.0.3-", "0.0.2-SNAPSHOT.011", "0.0.2-SNAPSHOT.11 ",
		"0.0.1", "0.0.1-SNAPSHOT.100", "0.0.2-SNAPSHOT", "0.0.2-SNAPSHOT.1",
		"0.0.2-SNAPSHOT.8", "0.0.2-SNAPSHOT.9", "0.0.2-SNAPSHOT.10",
		"0.0.2-SNAPSHOT.10.1", "0.0.2-SNAPSHOT.text", "0.0.2-beta.1",
		"0.0.2",
	} {
		if SupportsSessionOnlyEnrollment(version) {
			t.Errorf("accepted invalid or outdated client %q", version)
		}
	}
	for _, version := range []string{
		"0.0.2-SNAPSHOT.11", "0.0.2-SNAPSHOT.100",
		"0.0.3-SNAPSHOT.1", "0.0.3", "0.1.0", "1.0.0-rc.1", "1.0.0",
	} {
		if !SupportsSessionOnlyEnrollment(version) {
			t.Errorf("rejected newer client %q", version)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.3.4", "2.3.4", 0},
		{"0.0.1-SNAPSHOT.2", "0.0.1-SNAPSHOT.2", 0},
		{"0.0.1", "0.1.0", -1},
		{"2.3.4", "2.10.0", -1},
		{"2.10.0", "2.3.4", 1},
		{"0.0.1-SNAPSHOT", "0.0.1", -1},
		{"0.0.1", "0.0.1-SNAPSHOT", 1},
		{"0.0.1-SNAPSHOT", "0.0.1-SNAPSHOT.1", -1},
		{"0.0.1-SNAPSHOT.2", "0.0.1-SNAPSHOT.10", -1},
		{"0.0.1-SNAPSHOT.10", "0.0.1-SNAPSHOT.2", 1},
		{"1.0.0-99999999999999999999999999999999", "1.0.0-100000000000000000000000000000000", -1},
		{"1.0.0-99999999999999999999999999999999", "1.0.0-alpha", -1},
		{"1.0.0-1", "1.0.0-0a", -1},
		{"1.0.0-BETA", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha", 1},
		{"0.0.2-SNAPSHOT", "0.0.1", 1},
	}
	for _, tc := range cases {
		got, err := CompareVersions(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = (%d, %v), want (%d, nil)", tc.a, tc.b, got, err, tc.want)
		}
	}
	for _, bad := range []string{"dev", "", "0.0.0", "v1.2.3", "1.2.3+build.1", "1.2.3-01", "1.2.3-"} {
		if _, err := CompareVersions(bad, "1.0.0"); err == nil {
			t.Errorf("CompareVersions(%q, 1.0.0) accepted invalid version", bad)
		}
		if _, err := CompareVersions("1.0.0", bad); err == nil {
			t.Errorf("CompareVersions(1.0.0, %q) accepted invalid version", bad)
		}
	}
}

func TestParseManifestStrictValidation(t *testing.T) {
	fx := newTestReleaseFixture(t, "2.3.4")
	m, err := ParseManifest(fx.manifest)
	if err != nil || m.Version != "2.3.4" || m.Channel != ChannelStable {
		t.Fatalf("ParseManifest failed: %+v (%v)", m, err)
	}
	snapFx := newTestReleaseFixture(t, "0.0.1-SNAPSHOT.1")
	if sm, sErr := ParseManifest(snapFx.manifest); sErr != nil || sm.Channel != ChannelSnapshot {
		t.Fatalf("ParseManifest snapshot failed: %+v (%v)", sm, sErr)
	}

	raw := string(fx.manifest)
	for _, tc := range []struct {
		name, body string
	}{
		{"duplicate key", strings.Replace(raw, `"product":"memoh",`, `"product":"memoh","product":"memoh",`, 1)},
		{"unknown legacy field", strings.Replace(raw, `"product":"memoh",`, `"product":"memoh","manifest_sha256":"legacy",`, 1)},
		{"windows missing exe", strings.Replace(raw, `"memoh-2.3.4-windows-amd64.exe"`, `"memoh-2.3.4-windows-amd64"`, 1)},
		{"linux has exe", strings.Replace(raw, `"memoh-2.3.4-linux-amd64"`, `"memoh-2.3.4-linux-amd64.exe"`, 1)},
		{"unversioned binary name", strings.Replace(raw, `"memoh-2.3.4-linux-amd64"`, `"memoh"`, 1)},
		{"nested binary path", strings.Replace(raw, `"memoh-2.3.4-linux-amd64"`, `"linux-amd64/memoh"`, 1)},
		{"wrong version binary", strings.Replace(raw, `"memoh-2.3.4-linux-amd64"`, `"memoh-2.3.5-linux-amd64"`, 1)},
		{"url in file field", strings.Replace(raw, `"memoh-2.3.4-linux-amd64"`, `"https://evil.example/memoh-2.3.4-linux-amd64"`, 1)},
		{"unversioned installer", strings.Replace(raw, `"install-2.3.4.sh"`, `"install.sh"`, 1)},
		{"wrong version installer", strings.Replace(raw, `"install-2.3.4.ps1"`, `"install-2.3.5.ps1"`, 1)},
		{"channel mismatch", strings.Replace(raw, `"channel":"stable"`, `"channel":"snapshot"`, 1)},
		{"client_release mismatch", strings.Replace(raw, `"client_release":"2000003000004"`, `"client_release":"2000003000005"`, 1)},
		{"incomplete platforms", strings.Replace(raw, `"darwin-amd64":{"file":"memoh-2.3.4-darwin-amd64","size":100,"sha256":"`+strings.Repeat("a", 64)+`"},`, "", 1)},
	} {
		if _, err := ParseManifest([]byte(tc.body)); err == nil {
			t.Errorf("ParseManifest accepted invalid case %q", tc.name)
		}
	}
}

func TestFetchReleaseSingleManifestAndNoRedirects(t *testing.T) {
	fx := newTestReleaseFixture(t, "2.3.4")
	snapFx := newTestReleaseFixture(t, "0.0.1-SNAPSHOT.1")

	var redirectHit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectHit.Store(true)
	}))
	t.Cleanup(other.Close)

	var hits atomic.Int32
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch mode {
		case "redirect":
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		case "oversized":
			if r.URL.Path == "/latest.json" {
				_, _ = w.Write([]byte(strings.Repeat(" ", maxManifestBytes+1)))
				return
			}
		case "legacy-only":
			if r.URL.Path == "/v1/channels/stable.json" || r.URL.Path == "/v1/releases/2.3.4/manifest.json" {
				_, _ = w.Write(fx.manifest)
				return
			}
			http.NotFound(w, r)
			return
		case "snapshot":
			if r.URL.Path == "/latest.json" {
				_, _ = w.Write(snapFx.manifest)
				return
			}
		case "mismatch":
			if r.URL.Path == "/latest.json" {
				_, _ = w.Write([]byte(strings.Replace(string(fx.manifest), `"channel":"stable"`, `"channel":"snapshot"`, 1)))
				return
			}
		}
		if r.URL.Path == "/latest.json" {
			_, _ = w.Write(fx.manifest)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	rel, err := FetchRelease(t.Context(), nil, srv.URL)
	if err != nil || hits.Load() != 1 {
		t.Fatalf("FetchRelease failed or made unexpected request count=%d: %v", hits.Load(), err)
	}
	target := rel.InstallTarget()
	if target.Version != "2.3.4" || target.POSIXScriptSHA != strings.Repeat("c", 64) || target.WindowsScriptSHA != strings.Repeat("d", 64) {
		t.Fatalf("unexpected InstallTarget: %+v", target)
	}

	mode = "snapshot"
	if sRel, sErr := FetchRelease(t.Context(), nil, srv.URL); sErr != nil || sRel.Manifest.Version != "0.0.1-SNAPSHOT.1" || sRel.Manifest.Channel != ChannelSnapshot || hits.Load() != 2 {
		t.Fatalf("snapshot FetchRelease failed (hits=%d): %+v (%v)", hits.Load(), sRel, sErr)
	}
	mode = "ok"
	if rRel, rErr := FetchRelease(t.Context(), nil, srv.URL); rErr != nil || rRel.Manifest.Version != "2.3.4" || rRel.Manifest.Channel != ChannelStable || hits.Load() != 3 {
		t.Fatalf("stable switch FetchRelease failed (hits=%d): %+v (%v)", hits.Load(), rRel, rErr)
	}

	mode = "mismatch"
	if _, err := FetchRelease(t.Context(), nil, srv.URL); err == nil {
		t.Fatal("accepted manifest with mismatched channel and version")
	}

	mode = "legacy-only"
	if _, err := FetchRelease(t.Context(), nil, srv.URL); err == nil {
		t.Fatal("FetchRelease fell back to legacy nested paths")
	}

	mode = "oversized"
	if _, err := FetchRelease(t.Context(), nil, srv.URL); err == nil {
		t.Fatal("accepted oversized latest.json body")
	}

	mode = "redirect"
	custom := &http.Client{}
	if _, err := FetchRelease(t.Context(), custom, srv.URL); err == nil || redirectHit.Load() {
		t.Fatal("FetchRelease followed an HTTP redirect")
	}
}
