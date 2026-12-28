//go:build unix

package release

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenLocalPinsVerifiedImageAcrossRename(t *testing.T) {
	root := installPath(t)
	publish(t, signingKey(t), 7, "verified")
	active, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	f, n, err := OpenLocal(t.Context(), root)
	if err != nil || n != active.Number {
		t.Fatalf("open verified release: %d, %v", n, err)
	}
	defer func() { _ = f.Close() }()
	image, err := ExecutionPath(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(active.Path, active.Path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active.Path, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(image); err != nil || string(data) != "verified" {
		t.Fatalf("execution followed a replacement: %q, %v", data, err)
	}
}

func TestRejectWritableAncestorBeforeInstallation(t *testing.T) {
	parent := installPath(t)
	root := filepath.Join(parent, "private", "client")
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o720); err != nil { //nolint:gosec // G302: the installer must reject a group-writable ancestor.
		t.Fatal(err)
	}
	requests := publish(t, signingKey(t), 1, "core")
	if _, err := Update(t.Context(), root); !errors.Is(err, errUnsafe) || requests.Load() != 0 {
		t.Fatalf("installed below an unprotected ancestor: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a cache below an unprotected ancestor")
	}
}

func TestRejectRootSwapDuringDownload(t *testing.T) {
	key := signingKey(t)
	root := installPath(t)
	envelope := signed(t, key, describe(5, "valid"))
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == manifestPath {
			_, _ = io.WriteString(w, envelope)
			return
		}
		if err := os.Rename(root, root+".old"); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, "valid")
	})
	if _, err := Ensure(t.Context(), root, 0); !errors.Is(err, errUnsafe) {
		t.Fatalf("did not detect root swap: %v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("wrote into replacement: %v, %v", entries, err)
	}
}
