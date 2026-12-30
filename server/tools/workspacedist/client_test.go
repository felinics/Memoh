package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSharedDistributionUpdatesOnLoopback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs two signed CLI and daemon releases")
	}
	t.Chdir("../../..")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials sent to release host")
		}
		http.FileServer(http.Dir(filepath.Join(parent, "2"))).ServeHTTP(w, r)
	}))
	defer server.Close()
	for _, number := range []string{"1", "2"} {
		dir := filepath.Join(parent, number)
		args := []string{"prepare", number, runtime.GOOS, runtime.GOARCH, server.URL + "/manifest.json", base64.StdEncoding.EncodeToString(pub), dir}
		if err := run(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, request))
		if err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile("signature", ed25519.Sign(key, data), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = root.Close()
		if err := seal(dir, filepath.Join(dir, "signature")); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(parent, "1", fmt.Sprintf("memoh-1-%s-%s.tar.gz", runtime.GOOS, runtime.GOARCH))
	installDir := filepath.Join(parent, "installed")
	extractSealedClient(t, archive, installDir)
	launcher, _ := (build{OS: runtime.GOOS}).names()
	memohBin := filepath.Join(installDir, launcher)
	invoke := func(program, want string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), program, args...) //nolint:gosec // G204: test-built launcher in a private directory.
		cmd.Env = []string{"HOME=" + parent, "APPDATA=" + parent, "MEMOH_TOKEN=not-a-release-credential"}
		got, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(got), want) {
			t.Fatalf("%v: %s (%v)", args, got, err)
		}
	}
	invoke(memohBin, "memoh-core 1", "--version")
	invoke(memohBin, "memoh-core: 1", "launcher", "status")
	if hits.Load() != 0 {
		t.Fatal("offline commands contacted publisher")
	}
	invoke(memohBin, "memoh-core 2", "launcher", "update")
	invoke(memohBin, "memoh-core 2", "--version")
	invoke(memohBin, "removed: [1]", "launcher", "clean")
	if _, err := os.Stat(filepath.Join(installDir, "versions", "1")); !errors.Is(err, os.ErrNotExist) || hits.Load() != 2 {
		t.Fatalf("unexpected cleanup or publisher traffic: %v, %d", err, hits.Load())
	}
}

func extractSealedClient(t *testing.T, archive, installDir string) {
	t.Helper()
	if err := os.Mkdir(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(io.LimitReader(gz, 600<<20))
	for {
		header, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		name, pathErr := filepath.Localize(strings.TrimSuffix(header.Name, "/"))
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		mode := header.FileInfo().Mode().Perm()
		switch header.Typeflag {
		case tar.TypeDir:
			if mkdirErr := root.Mkdir(name, mode); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
		case tar.TypeReg:
			dst, openErr := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if openErr != nil {
				t.Fatal(openErr)
			}
			n, copyErr := io.Copy(dst, io.LimitReader(tr, 512<<20))
			if writeErr := errors.Join(copyErr, dst.Close()); writeErr != nil || n != header.Size {
				t.Fatalf("extract %s: wrote %d of %d bytes: %v", name, n, header.Size, writeErr)
			}
		default:
			t.Fatalf("unexpected archive entry: %s (type %d)", name, header.Typeflag)
		}
	}
}
