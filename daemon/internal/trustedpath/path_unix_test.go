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

func TestServicePathAllowedAndIsUserHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	binDir := filepath.Join(home, ".local", "bin")
	project := filepath.Join(base, "project")
	for _, dir := range []string{binDir, project} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(binDir, "memoh")
	homeRootLauncher := filepath.Join(home, "memoh")
	projectLauncher := filepath.Join(project, "memoh")
	for _, path := range []string{launcher, homeRootLauncher, projectLauncher} {
		if err = os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // G306: executable fixture in private temp dir.
			t.Fatal(err)
		}
	}
	homeLink := filepath.Join(base, "home-alias")
	if err = os.Symlink(home, homeLink); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	homeInfo, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	homeLinkInfo, err := os.Lstat(homeLink)
	if err != nil {
		t.Fatal(err)
	}
	homeLinkTargetInfo, err := os.Stat(homeLink)
	if err != nil {
		t.Fatal(err)
	}
	projectInfo, err := os.Stat(project)
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat("/")
	if err != nil {
		t.Fatal(err)
	}
	if !IsUserHome(homeInfo) || !IsUserHome(homeLinkTargetInfo) {
		t.Fatal("rejected physical user home directory")
	}
	if IsUserHome(nil) || IsUserHome(homeLinkInfo) || IsUserHome(projectInfo) || IsUserHome(rootInfo) {
		t.Fatal("accepted non-home, symlink, or root directory as user home")
	}

	if !ServicePathAllowed(launcher, home, home) || !ServicePathAllowed(launcher, home, "") || !ServicePathAllowed(launcher, "", home) {
		t.Fatal("rejected launcher in trusted home subdirectory")
	}
	if !ServicePathAllowed(launcher, homeLink, homeLink) {
		t.Fatal("rejected home symlink alias matching physical home identity")
	}
	for _, tc := range []struct {
		name, path, workdir, fileRoot string
	}{
		{"symlink ancestor", filepath.Join(homeLink, ".local", "bin", "memoh"), home, home},
		{"launcher in home root", homeRootLauncher, home, ""},
		{"path equals home", home, home, ""},
		{"install dir as project", launcher, binDir, ""},
		{"non-home file root", launcher, home, binDir},
		{"system root workdir", launcher, "/", ""},
		{"ordinary project launcher", projectLauncher, project, ""},
		{"ordinary project file root", projectLauncher, home, project},
		{"relative launcher path", "memoh", home, ""},
		{"missing parent dir", filepath.Join(home, "missing", "memoh"), home, ""},
	} {
		if ServicePathAllowed(tc.path, tc.workdir, tc.fileRoot) {
			t.Fatalf("accepted forbidden service path case %q", tc.name)
		}
	}

	t.Setenv("HOME", homeLink)
	if !IsUserHome(homeInfo) || !ServicePathAllowed(launcher, home, home) || ServicePathAllowed(homeRootLauncher, home, "") {
		t.Fatal("home symlink alias resolution did not follow physical identity")
	}

	t.Setenv("HOME", "/")
	if IsUserHome(rootInfo) || ServicePathAllowed(launcher, home, "") {
		t.Fatal("accepted root as user home")
	}

	t.Setenv("HOME", "relative/home")
	if IsUserHome(homeInfo) {
		t.Fatal("accepted relative HOME value")
	}

	t.Setenv("HOME", home)
	symLauncher := filepath.Join(binDir, "memoh-sym")
	if err = os.Symlink(launcher, symLauncher); err != nil {
		t.Fatal(err)
	}
	if TrustedFile(symLauncher, true) {
		t.Fatal("accepted symlink launcher")
	}
	hardLauncher := filepath.Join(binDir, "memoh-hard")
	if err = os.Link(launcher, hardLauncher); err != nil {
		t.Fatal(err)
	}
	if TrustedFile(hardLauncher, true) || TrustedFile(launcher, true) {
		t.Fatal("accepted hard-linked launcher")
	}
	if err = os.Remove(hardLauncher); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(launcher, 0o722); err != nil { //nolint:gosec // G302: verify rejection of world-writable launcher.
		t.Fatal(err)
	}
	if TrustedFile(launcher, true) {
		t.Fatal("accepted world-writable launcher")
	}
	if err = os.Chmod(launcher, 0o700); err != nil { //nolint:gosec // G302: restore owner-only executable fixture.
		t.Fatal(err)
	}
	if err = os.Chmod(binDir, 0o775); err != nil { //nolint:gosec // G302: verify rejection of group-writable parent directory.
		t.Fatal(err)
	}
	if TrustedDirectory(binDir) || TrustedFile(launcher, true) {
		t.Fatal("accepted group-writable parent directory")
	}
}
