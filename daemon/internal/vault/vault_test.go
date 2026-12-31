package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLegacyTargetKeyBindsWorkspaceAndConnector(t *testing.T) {
	t.Parallel()
	const origin = "https://connector.example"
	const id = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	first, err := legacyTargetKey(origin, id)
	if err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256([]byte("memoh.workspace.v1\x00" + origin + "\x00" + id))
	wantHex := hex.EncodeToString(wantSum[:])
	if !isHex64(first) || first != wantHex {
		t.Fatalf("legacyTargetKey = %q, want %q", first, wantHex)
	}
	for _, tc := range []struct {
		server, workspace string
		valid             bool
	}{
		{"https://other.example", id, true},
		{origin, "wks_01j9bjq7rkf0tbgt3a5c7w2nce", true},
		{origin, "usr_01j9bjq7rkf0tbgt3a5c7w2ncd", false},
		{origin, "wks_00000000000000000000000000", false},
		{"", id, false},
		{" https://connector.example", id, false},
		{"https://connector.example\n", id, false},
	} {
		other, e := legacyTargetKey(tc.server, tc.workspace)
		if (e == nil) != tc.valid || other == first {
			t.Errorf("legacyTargetKey(%q, %q) = (%q, %v); valid=%t", tc.server, tc.workspace, other, e, tc.valid)
		}
	}
}

func TestPurgeLegacyTargetRejectsInvalidInputsBeforeStorage(t *testing.T) {
	// Point storage env vars at an invalid path so any premature filesystem
	// access surfaces as ErrUnavailable rather than ErrInvalid.
	t.Setenv("HOME", "relative/home")
	if runtime.GOOS == "linux" {
		t.Setenv("XDG_STATE_HOME", "relative/state")
	}

	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		origin    string
		workspace string
	}{
		{"empty-origin", "", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"},
		{"whitespace-origin", " https://connector.example ", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"},
		{"control-origin", "https://connector.example\x00", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"},
		{"empty-workspace", "https://connector.example", ""},
		{"wrong-prefix", "https://connector.example", "usr_01j9bjq7rkf0tbgt3a5c7w2ncd"},
		{"zero-typeid", "https://connector.example", "wks_00000000000000000000000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := PurgeLegacyTarget(ctx, tc.origin, tc.workspace)
			if res.Removed || !errors.Is(err, ErrInvalid) {
				t.Fatalf("PurgeLegacyTarget(%s) = (%+v, %v); want (false, ErrInvalid)", tc.name, res, err)
			}
		})
	}
}

// TestVaultSourceContainsNoSecretReadWriteAPIs verifies structurally that the
// vault package cannot store, load, enumerate, or read static credentials.
func TestVaultSourceContainsNoSecretReadWriteAPIs(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	forbiddenTokens := []string{
		"wincred",
		"CredReadW",
		"CredEnumerateW",
		"CredWrite",
		"CredentialBlob",
		"mc_wk_",
		"io.ReadAll",
		"os.ReadFile",
		"os.OpenFile",
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Clean(name), nil, 0)
		if parseErr != nil {
			t.Fatalf("ParseFile(%s): %v", name, parseErr)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			var text string
			switch x := n.(type) {
			case *ast.Ident:
				text = x.Name
			case *ast.BasicLit:
				text = x.Value
			case *ast.ImportSpec:
				if x.Path != nil {
					text = x.Path.Value
				}
			default:
				return true
			}
			for _, tok := range forbiddenTokens {
				if strings.Contains(text, tok) {
					t.Fatalf("vault production file %s unexpectedly references forbidden symbol %q in %q", name, tok, text)
				}
			}
			return true
		})
	}
}
