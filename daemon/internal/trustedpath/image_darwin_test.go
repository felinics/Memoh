//go:build darwin

package trustedpath

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestValidExtendedSecurity(t *testing.T) {
	denyEntry := aclEntry{Flags: aclKindDeny}
	allowEntry := aclEntry{Flags: 1}
	auditEntry := aclEntry{Flags: 3}
	alarmEntry := aclEntry{Flags: 4}
	zeroEntry := aclEntry{Flags: 0}

	makeAttr := func(count uint32, entries ...aclEntry) extendedSecurityAttr {
		dataLen := fileSecHeader + aceSize*count
		out := extendedSecurityAttr{
			Length:     attrHeaderSize + dataLen,
			Offset:     attrDataOffset,
			DataLength: dataLen,
			Magic:      fileSecMagic,
			Count:      count,
		}
		copy(out.Entries[:], entries)
		return out
	}

	denyOne := makeAttr(1, denyEntry)
	denyTwo := makeAttr(2, denyEntry, denyEntry)
	allowOne := makeAttr(1, allowEntry)
	mixed := makeAttr(2, denyEntry, allowEntry)
	auditOne := makeAttr(1, auditEntry)
	alarmOne := makeAttr(1, alarmEntry)
	zeroOne := makeAttr(1, zeroEntry)
	emptyHeader := makeAttr(0)

	badMagic := denyOne
	badMagic.Magic ^= 1

	badOffset := extendedSecurityAttr{Length: attrHeaderSize, Offset: 0, DataLength: 0}
	badEmptyLength := extendedSecurityAttr{Length: attrHeaderSize + 4, Offset: attrDataOffset, DataLength: 0}

	tooMany := makeAttr(1, denyEntry)
	tooMany.Count = maxACLEntries + 1
	tooMany.DataLength = fileSecHeader + aceSize*tooMany.Count
	tooMany.Length = attrHeaderSize + tooMany.DataLength

	noACLCount := makeAttr(0)
	noACLCount.Count = ^uint32(0)

	truncatedData := denyOne
	truncatedData.DataLength--
	truncatedData.Length = attrHeaderSize + truncatedData.DataLength

	oversizedData := denyOne
	oversizedData.DataLength++
	oversizedData.Length = attrHeaderSize + oversizedData.DataLength

	mismatchedLength := denyOne
	mismatchedLength.Length++

	overflowData := extendedSecurityAttr{Length: attrHeaderSize - 1, Offset: attrDataOffset, DataLength: ^uint32(0)}

	for _, tc := range []struct {
		name        string
		attr        extendedSecurityAttr
		wantPublic  bool
		wantPrivate bool
	}{
		{"empty attribute", extendedSecurityAttr{Length: attrHeaderSize, Offset: attrDataOffset, DataLength: 0}, true, true},
		{"empty filesec header", emptyHeader, true, false},
		{"single deny entry", denyOne, true, false},
		{"multiple deny entries", denyTwo, true, false},
		{"allow entry", allowOne, false, false},
		{"mixed deny and allow", mixed, false, false},
		{"audit entry", auditOne, false, false},
		{"alarm entry", alarmOne, false, false},
		{"unknown zero kind", zeroOne, false, false},
		{"bad magic", badMagic, false, false},
		{"bad offset", badOffset, false, false},
		{"bad empty length", badEmptyLength, false, false},
		{"entry count past buffer", tooMany, false, false},
		{"sentinel entry count", noACLCount, false, false},
		{"truncated data length", truncatedData, false, false},
		{"oversized data length", oversizedData, false, false},
		{"mismatched total length", mismatchedLength, false, false},
		{"overflow data length", overflowData, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validExtendedSecurity(tc.attr, false); got != tc.wantPublic {
				t.Fatalf("validExtendedSecurity(private=false) = %t, want %t", got, tc.wantPublic)
			}
			if got := validExtendedSecurity(tc.attr, true); got != tc.wantPrivate {
				t.Fatalf("validExtendedSecurity(private=true) = %t, want %t", got, tc.wantPrivate)
			}
		})
	}
}

func TestProtectedFD(t *testing.T) {
	if ProtectedFD(-1, false) || ProtectedFD(-1, true) {
		t.Fatal("accepted negative descriptor")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(base, "dir")
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err = os.WriteFile(file, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}

	dirFlags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fileFlags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	writeFlags := unix.O_WRONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	assertProtectedFD(t, dir, dirFlags, true, true)
	assertProtectedFD(t, file, fileFlags, true, true)
	assertProtectedFD(t, file, writeFlags, true, true)

	t.Run("deny-only directory ACL", func(t *testing.T) {
		target := filepath.Join(base, "deny-dir")
		if subErr := os.Mkdir(target, 0o700); subErr != nil {
			t.Fatal(subErr)
		}
		setTestACL(t, target, "group:everyone deny delete")
		assertProtectedFD(t, target, dirFlags, true, false)
	})

	t.Run("allow directory ACL", func(t *testing.T) {
		target := filepath.Join(base, "allow-dir")
		if subErr := os.Mkdir(target, 0o700); subErr != nil {
			t.Fatal(subErr)
		}
		setTestACL(t, target, "group:everyone allow readattr")
		assertProtectedFD(t, target, dirFlags, false, false)
	})

	t.Run("deny-only file ACL", func(t *testing.T) {
		target := filepath.Join(base, "deny-file")
		if subErr := os.WriteFile(target, []byte("synthetic"), 0o600); subErr != nil {
			t.Fatal(subErr)
		}
		setTestACL(t, target, "group:everyone deny delete")
		assertProtectedFD(t, target, fileFlags, true, false)
		assertProtectedFD(t, target, writeFlags, true, false)
	})

	t.Run("allow file ACL", func(t *testing.T) {
		target := filepath.Join(base, "allow-file")
		if subErr := os.WriteFile(target, []byte("synthetic"), 0o600); subErr != nil {
			t.Fatal(subErr)
		}
		setTestACL(t, target, "group:everyone allow readattr")
		assertProtectedFD(t, target, fileFlags, false, false)
		assertProtectedFD(t, target, writeFlags, false, false)
	})
}

func assertProtectedFD(t *testing.T, path string, flags int, wantPublic, wantPrivate bool) {
	t.Helper()
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if got := ProtectedFD(fd, false); got != wantPublic {
		t.Fatalf("ProtectedFD(%s, private=false) = %t, want %t", path, got, wantPublic)
	}
	if got := ProtectedFD(fd, true); got != wantPrivate {
		t.Fatalf("ProtectedFD(%s, private=true) = %t, want %t", path, got, wantPrivate)
	}
}

func setTestACL(t *testing.T, path, entry string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/chmod", "+a", entry, path) //nolint:gosec // G204: fixed /bin/chmod binary with test-local ACL entry and temp path.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q %s: %v: %s", entry, path, err, out)
	}
	t.Cleanup(func() {
		clearCmd := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/chmod", "-N", path) //nolint:gosec // G204: fixed /bin/chmod binary clearing ACL on test temp path.
		_ = clearCmd.Run()
	})
}
