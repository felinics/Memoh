package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDistributionRequiresNewDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	root, err := openBuildDir("./build", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("build directory permissions: %v", info.Mode())
	}
	for _, dir := range []string{"build", ".", "", "build/../other", "missing/build"} {
		if other, openErr := openBuildDir(dir, true); openErr == nil {
			_ = other.Close()
			t.Fatalf("created or reused %q", dir)
		}
	}
}

func TestOfflineClientDistribution(t *testing.T) {
	t.Run("local signature", func(t *testing.T) { testDistribution(t, false) })
	t.Run("external signature", func(t *testing.T) { testDistribution(t, true) })
}

func testDistribution(t *testing.T, external bool) {
	t.Helper()
	key, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	write := func(name string, value []byte) {
		t.Helper()
		if mkdirErr := root.MkdirAll(filepath.Dir(name), 0o700); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if writeErr := root.WriteFile(name, value, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		data, readErr := root.ReadFile(name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	const (
		launcher  = "bin/memoh-client.exe"
		core      = "versions/42/memoh-client-core.exe"
		signature = "signature"
		archive   = "memoh-client-42-windows-amd64.tar.gz"
	)
	write(launcher, []byte("launcher"))
	write(core, []byte("core"))
	b := build{Release: 42, OS: "windows", Arch: "amd64", PublicKey: key}
	if err = b.writeRequest(root); err != nil {
		t.Fatal(err)
	}
	raw := read(request)
	sig := filepath.Join(dir, signature)
	write(signature, ed25519.Sign(signer, append(raw, '\n')))
	if seal(dir, sig) == nil {
		t.Fatal("accepted a signature over different bytes")
	}
	write(signature, ed25519.Sign(signer, raw))
	write("short", read(signature)[:ed25519.SignatureSize-1])
	write("long", append(read(signature), '\n'))
	for _, file := range []string{"", dir, sig + "/", dir + "/bin/../signature", filepath.Join(dir, "short"), filepath.Join(dir, "long")} {
		if seal(dir, file) == nil {
			t.Fatalf("accepted invalid signature path or contents: %q", file)
		}
	}
	if runtime.GOOS != "windows" {
		if err = root.Symlink(signature, "alias"); err != nil {
			t.Fatal(err)
		}
		if seal(dir, filepath.Join(dir, "alias")) == nil {
			t.Fatal("accepted a symlink instead of the signature file")
		}
	}
	for _, name := range []string{core, launcher} {
		original := read(name)
		write(name, []byte("replaced"))
		if seal(dir, sig) == nil {
			t.Fatalf("accepted a changed %s", name)
		}
		write(name, original)
	}
	for _, name := range []string{archive, manifest} {
		if _, statErr := root.Lstat(name); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no %s after failed sealing: %v", name, statErr)
		}
	}
	if external {
		sig = filepath.Join(t.TempDir(), "signed.bin")
		if err = os.WriteFile(sig, read(signature), 0o600); err != nil {
			t.Fatal(err)
		}
		write(signature, make([]byte, ed25519.SignatureSize))
	}
	if err = run(t.Context(), []string{"seal", dir, sig}); err != nil {
		t.Fatal(err)
	}
	signed := read(manifest)
	packed := read(archive)
	if !errors.Is(seal(dir, sig), os.ErrExist) || !bytes.Equal(read(manifest), signed) || !bytes.Equal(read(archive), packed) {
		t.Fatal("sealing again must not replace published files")
	}
	var envelope struct {
		Payload   []byte `json:"payload"`
		Signature []byte `json:"signature"`
	}
	if err = json.Unmarshal(signed, &envelope); err != nil || !bytes.Equal(raw, envelope.Payload) || !ed25519.Verify(key, raw, envelope.Signature) {
		t.Fatal("the published manifest does not match the signed request")
	}
	gz, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for _, want := range []entry{
		{"bin/", 0o700, nil},
		{launcher, 0o700, read(launcher)},
		{"bin/memoh.exe", 0o700, read(launcher)},
		{"versions/", 0o700, nil},
		{"versions/42/", 0o700, nil},
		{core, 0o700, read(core)},
		{"versions/42/manifest.json", 0o600, signed},
	} {
		h, err := tr.Next()
		if err != nil || h.Name != want.name || h.Mode != want.mode {
			t.Fatalf("expected %s, got %v: %v", want.name, h, err)
		}
		data, err := io.ReadAll(tr)
		if err != nil || !bytes.Equal(data, want.data) {
			t.Fatalf("invalid contents for %s: %v", want.name, err)
		}
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		t.Fatal("unexpected archive entries")
	}
}
