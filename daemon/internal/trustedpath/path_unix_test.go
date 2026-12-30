//go:build unix

package trustedpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrustedDirectoryAndFileChecks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "owned")
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !TrustedOwnedDirectory(dir) {
		t.Fatal("rejected private owned directory")
	}
	file := filepath.Join(dir, "memoh")
	if err = os.WriteFile(file, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // G306: executable fixture in private temp dir.
		t.Fatal(err)
	}
	if !TrustedFile(file, true) || !TrustedSystemOrUserFile(file, true) {
		t.Fatal("rejected valid owned executable")
	}
	link := filepath.Join(dir, "alias")
	if err = os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if TrustedFile(link, true) {
		t.Fatal("accepted symlink as trusted file")
	}
	if err = os.Chmod(file, 0o722); err != nil { //nolint:gosec // G302: verify rejection of world-writable file.
		t.Fatal(err)
	}
	if TrustedFile(file, true) || TrustedSystemOrUserFile(file, true) {
		t.Fatal("accepted world-writable file")
	}
	if err = os.Chmod(dir, 0o775); err != nil { //nolint:gosec // G302: verify rejection of group-writable directory.
		t.Fatal(err)
	}
	if TrustedOwnedDirectory(dir) {
		t.Fatal("accepted group-writable directory")
	}
	project := filepath.Join(base, "project")
	if err = os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if !OutsideProject(file, project, "") {
		t.Fatal("rejected sibling file as inside project")
	}
	if OutsideProject(filepath.Join(project, "memoh"), project, "") {
		t.Fatal("accepted file inside project")
	}
}
