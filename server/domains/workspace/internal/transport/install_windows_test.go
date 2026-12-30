//go:build windows

package transport

import (
	"archive/tar"
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestWindowsConnectInstallClient(t *testing.T) {
	rendered := renderWindowsConnectScript("https://memoh.example.com")
	for _, required := range []string{
		"Select-MemohBundle -Path", "Test-MemohArchiveLayout -ArchivePath",
		"[IO.FileAttributes]::ReparsePoint", "Test-MemohLauncherStatus -LauncherPath",
	} {
		if !strings.Contains(rendered, required) {
			t.Errorf("missing installer check: %s", required)
		}
	}
	for _, legacy := range []string{"memoh-$target", "memoh-${target}", "memoh-windows-$arch", "memoh-windows-${arch}"} {
		if strings.Contains(strings.ToLower(rendered), legacy) {
			t.Errorf("unexpected unversioned asset: %s", legacy)
		}
	}
	functions, _, ok := strings.Cut(windowsConnectInstallClient, "\nif (!(Test-Path -LiteralPath $installRoot))")
	if !ok {
		t.Fatal("cannot isolate installer functions")
	}
	dir := t.TempDir()
	const target = "windows-amd64"
	digest := strings.Repeat("b", 64)
	for _, highest := range []string{"1700000000124", "9007199254740993", "18446744073709551615"} {
		writeReleaseFile(t, dir, highest+".txt", []byte(selectionManifest(target, highest, digest)))
	}
	const suffix = "  memoh-42-windows-amd64.tar.gz\r\n"
	writeReleaseFile(t, dir, "conflict.txt", []byte(digest+suffix+strings.Repeat("a", 64)+suffix))
	launcher, core := []byte("launcher"), []byte("core")
	archive, _, manifest := buildSignedTestBundle(t, 42, "windows", "amd64", launcher, core)
	writeReleaseFile(t, dir, "valid.tar.gz", archive)
	valid := testBundleEntries("42", "windows", launcher, core, manifest)
	for label, entries := range map[string][]testBundleEntry{
		"bare":    {{name: "memoh.exe", mode: 0o700, kind: tar.TypeReg, data: core}},
		"missing": valid[:5],
		"wrong":   testBundleEntries("41", "windows", launcher, core, manifest),
		"extra":   append(valid, testBundleEntry{name: "extra", mode: 0o600, kind: tar.TypeReg, data: core}),
	} {
		writeReleaseFile(t, dir, label+".tar.gz", packTestBundle(t, entries))
	}
	const checks = `
foreach ($version in @('1700000000124', '9007199254740993', '18446744073709551615')) {
    $chosen = Select-MemohBundle -Path "$version.txt" -Target 'windows-amd64'
    if ($chosen.ReleaseText -cne $version -or $chosen.File -cne "memoh-$version-windows-amd64.tar.gz" -or $chosen.Hash -cne ('b' * 64)) {
        throw "Incorrect selection for $version"
    }
}
try {
    Select-MemohBundle -Path 'conflict.txt' -Target 'windows-amd64'
    throw 'Accepted conflicting checksums'
} catch {
    if ($_.Exception.Message -cne 'Conflicting checksums manifest.') { throw }
}
Test-MemohArchiveLayout -ArchivePath 'valid.tar.gz' -ReleaseText '42'
foreach ($label in @('bare', 'missing', 'wrong', 'extra')) {
    try {
        Test-MemohArchiveLayout -ArchivePath "$label.tar.gz" -ReleaseText '42'
        throw "Accepted invalid archive: $label"
    } catch {
        if ($_.Exception.Message -cne 'Invalid signed client layout.') { throw }
    }
}
Write-Output 'installer-checks-passed'
`
	writeReleaseFile(t, dir, "probe.ps1", []byte("$ErrorActionPreference = 'Stop'\n"+functions+checks))
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", "-")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("& .\\probe.ps1\r\n")
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("installer-checks-passed")) {
		t.Fatalf("PowerShell installer checks: %v: %s", err, out)
	}
}
