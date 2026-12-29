package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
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
	dir := filepath.Join(parent, "1")
	if err := os.Rename(filepath.Join(dir, manifest), filepath.Join(dir, "versions", "1", manifest)); err != nil {
		t.Fatal(err)
	}
	launcher, _ := (build{OS: runtime.GOOS}).names()
	daemon := filepath.Join(dir, launcher)
	cli := filepath.Join(dir, "bin", "memoh"+filepath.Ext(launcher))
	invoke := func(program, want string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), program, args...) //nolint:gosec // G204: test-built launcher in a private directory.
		cmd.Env = []string{"HOME=" + parent, "APPDATA=" + parent, "MEMOH_TOKEN=not-a-release-credential"}
		got, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(got), want) {
			t.Fatalf("%v: %s (%v)", args, got, err)
		}
	}
	invoke(cli, "memoh 1", "--version")
	invoke(cli, "memoh-client-core: 1", "launcher", "status")
	if hits.Load() != 0 {
		t.Fatal("offline commands contacted publisher")
	}
	invoke(cli, "memoh-client-core 2", "launcher", "update")
	invoke(cli, "memoh 2", "--version")
	invoke(daemon, "memoh-client-core 2", "--version")
	invoke(cli, "removed: [1]", "launcher", "clean")
	if _, err := os.Stat(filepath.Join(dir, "versions", "1")); !errors.Is(err, os.ErrNotExist) || hits.Load() != 2 {
		t.Fatalf("unexpected cleanup or publisher traffic: %v, %d", err, hits.Load())
	}
}
