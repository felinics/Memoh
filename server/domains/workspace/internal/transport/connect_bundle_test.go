package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var bundleTestPlatforms = []string{
	"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64",
}

type testBundleEntry struct {
	name string
	mode int64
	kind byte
	link string
	data []byte
}

func TestParseReleaseBundleAssetAndChecksumsManifest(t *testing.T) {
	for _, platform := range bundleTestPlatforms {
		osName, arch, _ := strings.Cut(platform, "-")
		for _, rel := range []uint64{1, 42, 1700000000123, math.MaxUint64} {
			text := strconv.FormatUint(rel, 10)
			name := "memoh-" + text + "-" + platform + ".tar.gz"
			got, ok := parseReleaseBundleAsset(name)
			if !ok || got.Name != name || got.Release != rel || got.ReleaseText != text ||
				got.OS != osName || got.Arch != arch || got.Platform != platform {
				t.Errorf("parse %q: %+v, %t", name, got, ok)
			}
		}
	}
	for _, name := range []string{
		"memoh-linux-amd64.tar.gz", "memoh-linux-amd64", "memoh-windows-amd64.exe",
		"memoh-0-linux-amd64.tar.gz", "memoh-042-linux-amd64.tar.gz",
		"memoh-18446744073709551616-linux-amd64.tar.gz", "memoh-42-freebsd-amd64.tar.gz",
		"memoh-42-linux-amd64.exe",
	} {
		if _, ok := parseReleaseBundleAsset(name); ok {
			t.Errorf("accepted %q", name)
		}
	}

	const (
		first = "memoh-42-darwin-arm64.tar.gz"
		last  = "memoh-42-linux-amd64.tar.gz"
	)
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	input := strings.ToUpper(b) + " *" + last + "\r\n" + a + "  memoh-linux-amd64.tar.gz\r\n" +
		a + "  memoh-linux-amd64\r\n" + strings.ToUpper(a) + "  " + first + "\r\n" + b + "  " + last + "\r\n"
	idx, err := parseChecksumsManifest([]byte(input))
	want := a + "  " + first + "\n" + b + "  " + last + "\n"
	if err != nil || string(idx.format()) != want || len(idx.digests) != 2 {
		t.Fatalf("normalized manifest = %q, %v", idx.format(), err)
	}
	for _, bad := range []string{
		a + "  " + last + "\n" + b + " *" + last, "xyz  " + last, a, a + "  " + last + " extra",
	} {
		if _, err := parseChecksumsManifest([]byte(bad)); !errors.Is(err, errConflictingChecksums) {
			t.Errorf("manifest %q: %v", bad, err)
		}
	}
}

func TestValidateSignedBundleArchiveAllPlatforms(t *testing.T) {
	for _, platform := range bundleTestPlatforms {
		t.Run(platform, func(t *testing.T) {
			asset := testReleaseAsset(t, "memoh-42-"+platform+".tar.gz")
			archive, digest, _ := buildSignedTestBundle(t, 42, asset.OS, asset.Arch, []byte("launcher"), []byte("core"))
			if err := validateSignedBundleArchive(bytes.NewReader(archive), asset, digest); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestValidateSignedBundleArchiveRejectsMalformedLayoutsWithMatchingSHA256(t *testing.T) {
	asset := testReleaseAsset(t, "memoh-42-linux-amd64.tar.gz")
	launcher, core := []byte("launcher"), []byte("core")
	manifest := testBundleManifest(t, 42, "linux", "amd64", core)
	valid := testBundleEntries("42", "linux", launcher, core, manifest)
	cases := malformedTestLayouts(valid)
	linked := slices.Clone(valid)
	linked[4] = testBundleEntry{name: valid[4].name, kind: tar.TypeLink, link: "bin/memoh"}
	cases["hard link"] = linked
	cases["Windows executables"] = testBundleEntries("42", "windows", launcher, core, manifest)
	cases["wrong signed release"] = testBundleEntries("42", "linux", launcher, core, testBundleManifest(t, 41, "linux", "amd64", core))
	cases["wrong signed OS"] = testBundleEntries("42", "linux", launcher, core, testBundleManifest(t, 42, "darwin", "amd64", core))
	cases["modified core"] = testBundleEntries("42", "linux", launcher, []byte("Core"), manifest)
	var env signedEnvelope
	if err := json.Unmarshal(manifest, &env); err != nil {
		t.Fatal(err)
	}
	env.Signature = env.Signature[:ed25519.SignatureSize-1]
	cases["short signature"] = testBundleEntries("42", "linux", launcher, core, marshalBundleJSON(t, env))
	for label, extra := range map[string]testBundleEntry{
		"traversal":     {name: "../evil", kind: tar.TypeReg, data: core},
		"duplicate":     valid[1],
		"extra version": {name: "versions/43/memoh-core", kind: tar.TypeReg, data: core},
	} {
		cases[label] = append(slices.Clone(valid), extra)
	}
	for label, entries := range cases {
		t.Run(label, func(t *testing.T) {
			archive := packTestBundle(t, entries)
			err := validateSignedBundleArchive(bytes.NewReader(archive), asset, bundleDigest(archive))
			if !errors.Is(err, errInvalidBundle) {
				t.Fatalf("expected invalid layout or manifest, got %v", err)
			}
		})
	}
}

func TestValidateSignedBundleArchiveRejectsOuterChecksumMismatch(t *testing.T) {
	asset := testReleaseAsset(t, "memoh-42-linux-amd64.tar.gz")
	archive, _, _ := buildSignedTestBundle(t, 42, "linux", "amd64", []byte("launcher"), []byte("core"))
	if err := validateSignedBundleArchive(bytes.NewReader(archive), asset, strings.Repeat("0", 64)); err == nil {
		t.Fatal("accepted incorrect outer checksum")
	}
}

func testReleaseAsset(t *testing.T, name string) releaseBundleAsset {
	t.Helper()
	asset, ok := parseReleaseBundleAsset(name)
	if !ok {
		t.Fatalf("invalid fixture name: %s", name)
	}
	return asset
}

func bundleDigest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Keep both installers on the same selection vectors, including adjacent
// integers that would compare equal after conversion to floating point.
func selectionManifest(target, highest, digest string) string {
	other := "windows-arm64"
	if target == other {
		other = "linux-amd64"
	}
	decoy := strings.Repeat("a", 64)
	legacy := decoy + "  memoh-" + target + ".tar.gz\r\n"
	versions := []string{"1", "0", "00", "01", "042", "10", "9", "18446744073709551616", "1700000000123", "42", "2"}
	if highest != "1700000000124" {
		versions = append(versions, "9007199254740992", "1700000000124")
	}
	if highest == "18446744073709551615" {
		versions = append(versions, "9007199254740993")
	}
	if highest == "9007199254740993" {
		slices.Reverse(versions)
	}
	var sums strings.Builder
	sums.WriteString(legacy)
	sums.WriteString(" \t\r\n")
	sums.WriteString(decoy + "  memoh-18446744073709551615-" + other + ".tar.gz\r\n")
	for i, version := range versions {
		if i == 2 || i == len(versions)-1 {
			sums.WriteString(strings.ToUpper(digest) + " *memoh-" + highest + "-" + target + ".tar.gz\r\n")
		}
		sums.WriteString(decoy + "  memoh-" + version + "-" + target + ".tar.gz\r\n")
	}
	sums.WriteString(legacy)
	return sums.String()
}

func marshalBundleJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testBundleManifest(t *testing.T, rel uint64, osName, arch string, core []byte) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	payload := marshalBundleJSON(t, signedPayload{
		Release: rel, OS: osName, Arch: arch, Size: int64(len(core)), SHA256: bundleDigest(core),
	})
	return marshalBundleJSON(t, signedEnvelope{Payload: payload, Signature: ed25519.Sign(key, payload)})
}

func buildSignedTestBundle(t *testing.T, rel uint64, osName, arch string, launcher, core []byte) ([]byte, string, []byte) {
	t.Helper()
	manifestBytes := testBundleManifest(t, rel, osName, arch, core)
	archive := packTestBundle(t, testBundleEntries(strconv.FormatUint(rel, 10), osName, launcher, core, manifestBytes))
	return archive, bundleDigest(archive), manifestBytes
}

func testBundleEntries(release, osName string, launcher, core, manifest []byte) []testBundleEntry {
	ext := ""
	if osName == "windows" {
		ext = ".exe"
	}
	version := "versions/" + release + "/"
	return []testBundleEntry{
		{name: "bin/", mode: 0o700, kind: tar.TypeDir},
		{name: "bin/memoh" + ext, mode: 0o700, kind: tar.TypeReg, data: launcher},
		{name: "versions/", mode: 0o700, kind: tar.TypeDir},
		{name: version, mode: 0o700, kind: tar.TypeDir},
		{name: version + "memoh-core" + ext, mode: 0o700, kind: tar.TypeReg, data: core},
		{name: version + "manifest.json", mode: 0o600, kind: tar.TypeReg, data: manifest},
	}
}

func bareTestBundle(core []byte) []testBundleEntry {
	return []testBundleEntry{{name: "memoh", mode: 0o700, kind: tar.TypeReg, data: core}}
}

func malformedTestLayouts(valid []testBundleEntry) map[string][]testBundleEntry {
	wrongVersion := slices.Clone(valid)
	for i := range wrongVersion {
		wrongVersion[i].name = strings.Replace(wrongVersion[i].name, "versions/42/", "versions/41/", 1)
	}
	linked := slices.Clone(valid)
	linked[4] = testBundleEntry{name: valid[4].name, kind: tar.TypeSymlink, link: "../../bin/memoh"}
	return map[string][]testBundleEntry{
		"bare executable":  bareTestBundle(valid[4].data),
		"empty versions":   valid[:3],
		"missing core":     slices.Delete(slices.Clone(valid), 4, 5),
		"missing manifest": valid[:5],
		"wrong version":    wrongVersion,
		"symlink":          linked,
	}
}

func packTestBundle(t *testing.T, entries []testBundleEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.kind, Linkname: e.link, Size: int64(len(e.data))}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if len(e.data) > 0 {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
