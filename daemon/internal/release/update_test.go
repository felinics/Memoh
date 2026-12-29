package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const manifestPath = "/channel/manifest.json"

func installPath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "client")
}

func signingKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	old := PublicKey
	t.Cleanup(func() { PublicKey = old })
	PublicKey = base64.StdEncoding.EncodeToString(pub)
	return key
}

func signed(t *testing.T, key ed25519.PrivateKey, m manifest) string {
	t.Helper()
	payload, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"payload":"%s","signature":"%s"}`, base64.StdEncoding.EncodeToString(payload),
		base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload)))
}

func describe(number uint64, body string) manifest {
	return manifest{Release: number, OS: runtime.GOOS, Arch: runtime.GOARCH, Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
}

func serve(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewTestServer(t, handler)
	oldURL, oldTransport := ManifestURL, client.Transport
	t.Cleanup(func() {
		ManifestURL, client.Transport = oldURL, oldTransport
	})
	ManifestURL = "https://publisher.test" + manifestPath
	client.Transport = server.Client().Transport
}

func publish(t *testing.T, key ed25519.PrivateKey, n uint64, body string) *atomic.Int32 {
	t.Helper()
	envelope := signed(t, key, describe(n, body))
	var requests atomic.Int32
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.TLS == nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected release request")
		}
		switch r.RequestURI {
		case manifestPath:
			_, _ = io.WriteString(w, envelope)
		case fmt.Sprintf("/channel/versions/%d/%s", n, binaryName()):
			_, _ = io.WriteString(w, body)
		default:
			t.Errorf("unexpected path: %s", r.RequestURI)
			http.NotFound(w, r)
		}
	})
	return &requests
}

func TestConcurrentInstallAndOfflineSelection(t *testing.T) {
	key := signingKey(t)
	root := installPath(t)
	requests := publish(t, key, 9, "original")
	if _, err := Local(t.Context(), root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing installation: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("local lookup created the installation")
	}
	want := Installed{Number: 9, Path: filepath.Join(root, "versions", "9", binaryName())}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if got, err := Ensure(t.Context(), root, 0); err != nil || got != want {
				t.Errorf("concurrent install: %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	if got, err := Ensure(t.Context(), root, 9); err != nil || got != want || requests.Load() != 2 {
		t.Fatalf("expected one download: %+v, %v, %d requests", got, err, requests.Load())
	}
	if got, err := Update(t.Context(), root); err != nil || got != want || requests.Load() != 3 {
		t.Fatalf("same release should only fetch the manifest: %+v, %v", got, err)
	}
	ManifestURL = ""
	if got, err := Ensure(t.Context(), root, 0); err != nil || got != want {
		t.Fatalf("offline launch: %+v, %v", got, err)
	}
	publish(t, key, 11, "new version")
	if got, err := Ensure(t.Context(), root, 10); err != nil || got.Number != 11 {
		t.Fatalf("minimum upgrade: %+v, %v", got, err)
	}
	if data, err := os.ReadFile(want.Path); err != nil || string(data) != "original" {
		t.Fatal("replaced the previous release")
	}
}

func TestRejectedUpdatesPreserveActiveRelease(t *testing.T) {
	root := installPath(t)
	key := signingKey(t)
	publish(t, key, 8, "old")
	old, err := Ensure(t.Context(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := describe(9, "new")
	valid := signed(t, key, m)
	wrongOS, wrongArch, oversized := m, m, m
	wrongOS.OS, wrongArch.Arch, oversized.Size = "unknown", "unknown", maxBinary+1
	for _, tc := range []struct {
		name, envelope, binary string
		requests               int32
	}{
		{"signature", signed(t, other, m), "new", 1},
		{"oversized manifest", valid + strings.Repeat(" ", maxManifest), "new", 1},
		{"os", signed(t, key, wrongOS), "new", 1},
		{"arch", signed(t, key, wrongArch), "new", 1},
		{"size limit", signed(t, key, oversized), "new", 1},
		{"downgrade", signed(t, key, describe(7, "new")), "new", 1},
		{"reissued number", signed(t, key, describe(8, "new")), "new", 1},
		{"manifest redirect", "redirect", "new", 1},
		{"binary redirect", valid, "redirect", 2},
		{"short body", valid, "ne", 2},
		{"extra bytes", valid, "new!", 2},
		{"wrong digest", valid, "bad", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			serve(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				value := tc.binary
				if r.URL.Path == manifestPath {
					value = tc.envelope
				}
				if value == "redirect" {
					http.Redirect(w, r, "https://other.test/other", http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, value)
			})
			if got, updateErr := Update(t.Context(), root); updateErr == nil || got != (Installed{}) || requests.Load() != tc.requests {
				t.Fatalf("unexpected update: %+v, %v, %d requests", got, updateErr, requests.Load())
			}
			if got, localErr := Local(t.Context(), root); localErr != nil || got != old {
				t.Fatalf("lost prior release: %+v, %v", got, localErr)
			}
			entries, readErr := os.ReadDir(filepath.Join(root, versions))
			if readErr != nil || len(entries) != 1 {
				t.Fatalf("incomplete update left behind: %v, %v", entries, readErr)
			}
		})
	}
	if _, err = Ensure(t.Context(), root, 10); err == nil {
		t.Fatal("accepted an unmet server minimum")
	}
}

func TestOnlyConfiguredPublisherCanInstall(t *testing.T) {
	key := signingKey(t)
	root := installPath(t)
	requests := publish(t, key, 4, "binary")
	source := ManifestURL
	for _, invalid := range []string{"", "http://publisher.test/manifest.json", "https://user@publisher.test/manifest.json", source + "?data", source + "#data"} {
		ManifestURL = invalid
		if _, err := Update(t.Context(), root); err == nil {
			t.Errorf("unexpectedly accepted source %q", invalid)
		}
	}
	ManifestURL = source
	PublicKey = ""
	if _, err := Ensure(t.Context(), root, 0); err == nil || requests.Load() != 0 {
		t.Fatal("unconfigured publisher allowed a download")
	}
}

func TestLocalRefusesReplacedActiveRelease(t *testing.T) {
	key := signingKey(t)
	for _, target := range []string{"binary", "manifest", "number", "missing", "hard link", "link to binary", "link to release", "link to versions", "link to root", "not executable"} {
		if runtime.GOOS == "windows" && (strings.HasPrefix(target, "link to") || target == "not executable") {
			continue
		}
		t.Run(target, func(t *testing.T) {
			root := installPath(t)
			publish(t, key, 9, "older")
			if _, err := Ensure(t.Context(), root, 0); err != nil {
				t.Fatal(err)
			}
			requests := publish(t, key, 10, "newer")
			active, err := Update(t.Context(), root)
			if err != nil || active.Number != 10 {
				t.Fatalf("update: %+v, %v", active, err)
			}
			dir := filepath.Dir(active.Path)
			switch target {
			case "binary":
				err = os.WriteFile(active.Path, []byte("other"), 0o600)
			case "manifest":
				err = os.WriteFile(filepath.Join(dir, manifestFile), []byte("{}"), 0o600)
			case "number":
				err = os.Rename(dir, filepath.Join(root, versions, "11"))
			case "missing":
				err = os.Remove(active.Path)
			case "hard link":
				err = os.Link(active.Path, filepath.Join(root, "alias"))
			case "not executable":
				err = os.Chmod(active.Path, 0o600)
			default:
				path := map[string]string{"link to binary": active.Path, "link to release": dir, "link to versions": filepath.Dir(dir), "link to root": root}[target]
				other := filepath.Join(filepath.Dir(path), ".original")
				if err = os.Rename(path, other); err == nil {
					err = os.Symlink(".original", path)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, lookupErr := Ensure(t.Context(), root, 0); lookupErr == nil || got != (Installed{}) || requests.Load() != 2 {
				t.Fatalf("expected local refusal without fallback or download: %+v, %v", got, lookupErr)
			}
		})
	}
}

func TestBuildIsReleaseFloor(t *testing.T) {
	old := Build
	t.Cleanup(func() { Build = old })
	Build = "dev"
	if Number() != 0 {
		t.Fatal("development build advertised a release")
	}
	Build = "10"
	key := signingKey(t)
	requests := publish(t, key, 9, "old")
	if _, err := Ensure(t.Context(), installPath(t), 0); err == nil || requests.Load() != 1 {
		t.Fatal("allowed a first install older than the launcher")
	}
}

func TestUpdateCannotReturnAnOlderSelection(t *testing.T) {
	key := signingKey(t)
	root := installPath(t)
	publish(t, key, 4, "old")
	if _, err := Update(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	publish(t, key, 5, "valid")
	active, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	envelope := signed(t, key, describe(5, "valid"))
	serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if moveErr := os.Rename(filepath.Dir(active.Path), filepath.Join(root, "moved")); moveErr != nil {
			t.Error(moveErr)
		}
		_, _ = io.WriteString(w, envelope)
	})
	if got, updateErr := Update(t.Context(), root); updateErr == nil || got != (Installed{}) {
		t.Fatalf("did not detect selection change: %+v, %v", got, updateErr)
	}
}

func TestReleaseClientEnforcesPQCTLS13AndRejectsTLS12(t *testing.T) {
	baseTr, ok := client.Transport.(*http.Transport)
	if !ok || baseTr.TLSClientConfig == nil {
		t.Fatalf("release client Transport = %T, want *http.Transport with TLSClientConfig", client.Transport)
	}
	if baseTr.TLSClientConfig.MinVersion != tls.VersionTLS13 || baseTr.TLSClientConfig.CurvePreferences != nil || baseTr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("release TLSClientConfig = %+v, want TLS 1.3 with Go default PQC curves", baseTr.TLSClientConfig)
	}

	pqcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !kcrypto.IsPQCCurve(r.TLS.CurveID) {
			t.Errorf("release fetch did not negotiate TLS 1.3 with PQC KEM: %+v", r.TLS)
			http.Error(w, "pqc tls 1.3 required", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(pqcSrv.Close)

	tls12Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "downgraded")
	}))
	tls12Srv.TLS = &tls.Config{ //nolint:gosec // G402: synthetic TLS 1.2 server fixture verifying TLS 1.3 rejection.
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
	}
	tls12Srv.StartTLS()
	t.Cleanup(tls12Srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(pqcSrv.Certificate())
	roots.AddCert(tls12Srv.Certificate())

	oldTransport := client.Transport
	t.Cleanup(func() { client.Transport = oldTransport })
	cloned := baseTr.Clone()
	cloned.TLSClientConfig = baseTr.TLSClientConfig.Clone()
	cloned.TLSClientConfig.RootCAs = roots
	client.Transport = cloned

	u, err := url.Parse(pqcSrv.URL + manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	body, err := fetch(t.Context(), u)
	if err != nil {
		t.Fatalf("fetch over PQC TLS 1.3 failed: %v", err)
	}
	_ = body.Close()

	u12, err := url.Parse(tls12Srv.URL + manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if body12, err12 := fetch(t.Context(), u12); err12 == nil {
		_ = body12.Close()
		t.Fatal("expected release client to reject TLS 1.2 peer")
	}
}
