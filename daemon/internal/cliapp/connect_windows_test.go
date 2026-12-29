package cliapp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectWindowsFinalPath(t *testing.T) {
	const (
		guidPath = `\\?\Volume{01234567-89ab-cdef-0123-456789abcdef}\real\parent`
		uncPath  = `\\?\UNC\fileserver\share\project`
		dosPath  = `\\?\X:\project`
	)

	t.Run("prefers normalized volume GUID path", func(t *testing.T) {
		var seen []uint32
		got, ok := selectWindowsFinalPath(func(flags uint32) (string, error) {
			seen = append(seen, flags)
			if flags == (winVolumeNameGUID | winFileNameNormalized) {
				return guidPath, nil
			}
			return dosPath, nil
		})
		if !ok || got != guidPath || len(seen) != 1 {
			t.Fatalf("selectWindowsFinalPath = (%q, %t), flags=%v; want (%q, true)", got, ok, seen, guidPath)
		}
	})

	t.Run("accepts normalized UNC path when volume GUID is unavailable", func(t *testing.T) {
		got, ok := selectWindowsFinalPath(func(flags uint32) (string, error) {
			if flags == (winVolumeNameGUID | winFileNameNormalized) {
				return "", errors.New("not a local volume")
			}
			return uncPath, nil
		})
		if !ok || got != uncPath {
			t.Fatalf("selectWindowsFinalPath = (%q, %t); want (%q, true)", got, ok, uncPath)
		}
	})

	t.Run("rejects DOS drive fallback when GUID cannot be confirmed", func(t *testing.T) {
		for name, bad := range map[string]string{
			"drive letter":       dosPath,
			"malformed GUID":     `\\?\Volume{not-a-guid}\project`,
			"GUID missing slash": `\\?\Volume{01234567-89ab-cdef-0123-456789abcdef}`,
			"UNC missing share":  `\\?\UNC\fileserver`,
			"UNC empty share":    `\\?\UNC\fileserver\`,
			"UNC empty server":   `\\?\UNC\\share`,
			"empty final path":   "",
		} {
			t.Run(name, func(t *testing.T) {
				got, ok := selectWindowsFinalPath(func(uint32) (string, error) {
					return bad, nil
				})
				if ok || got != "" {
					t.Fatalf("accepted unsafe final path %q -> %q", bad, got)
				}
			})
		}
	})
}

func TestResolveWindowsDirIdentityAndAliases(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	nested := filepath.Join(project, "sub")
	sibling := filepath.Join(root, "state")
	for _, dir := range []string{nested, sibling} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	gotProject, info, ok := resolveDirIdentity(project)
	if !ok || !info.IsDir() {
		t.Fatalf("resolveDirIdentity(%q) failed", project)
	}
	if !isWindowsVolumeGUIDPath(gotProject) && !isWindowsUNCPath(gotProject) {
		t.Fatalf("resolveDirIdentity(%q) returned non-canonical path %q", project, gotProject)
	}

	// Same-volume aliases (extended-length prefix and case variation) must
	// resolve to the same physical directory and be detected as overlapping.
	extendedAlias := `\\?\` + strings.TrimPrefix(project, `\\?\`)
	caseAlias := strings.ToUpper(project)
	for name, alias := range map[string]string{
		"extended-length alias": extendedAlias,
		"case-variant alias":    caseAlias,
	} {
		gotAlias, aliasInfo, aliasOK := resolveDirIdentity(alias)
		if !aliasOK || !os.SameFile(info, aliasInfo) {
			t.Fatalf("%s %q did not match physical dir %q (got=%q ok=%t)", name, alias, project, gotAlias, aliasOK)
		}
		if disjointFromDirs(alias, project) || disjointFromDirs(alias, nested) {
			t.Fatalf("%s %q was treated as disjoint from project or nested dir", name, alias)
		}
	}
	if !disjointFromDirs(sibling, project) {
		t.Fatalf("sibling %q was rejected against %q", sibling, project)
	}
}
