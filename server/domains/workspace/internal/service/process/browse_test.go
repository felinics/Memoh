package process

import (
	"io/fs"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestBuildDirectoryListingFiltersAndSortsDirectories(t *testing.T) {
	t.Parallel()

	listing := buildDirectoryListing("/home/dev/project", []public.FileInfo{
		{Name: "README.md", Mode: 0o644},
		{Name: "src", Mode: fs.ModeDir | 0o755},
		{Name: "Docs", Mode: fs.ModeDir | 0o755},
		{Name: "api", Mode: fs.ModeDir | 0o755},
	}, true)

	if listing.ResolvedPath != "/home/dev/project" {
		t.Fatalf("ResolvedPath = %q", listing.ResolvedPath)
	}
	if listing.ParentPath != "/home/dev" {
		t.Fatalf("ParentPath = %q, want /home/dev", listing.ParentPath)
	}
	if !listing.Truncated {
		t.Fatal("expected Truncated = true")
	}
	if len(listing.Entries) != 3 {
		t.Fatalf("len(Entries) = %d, want 3", len(listing.Entries))
	}
	want := []struct{ name, path string }{
		{"api", "/home/dev/project/api"},
		{"Docs", "/home/dev/project/Docs"},
		{"src", "/home/dev/project/src"},
	}
	for i, w := range want {
		if listing.Entries[i].Name != w.name || listing.Entries[i].Path != w.path || !listing.Entries[i].IsDir {
			t.Fatalf("entry[%d] = %+v, want %+v", i, listing.Entries[i], w)
		}
	}
}

func TestParentAndJoinRemotePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		path   string
		parent string
	}{
		{".", ""},
		{"/", ""},
		{"/home", "/"},
		{"/home/dev/", "/home"},
		{"sub", "."},
		{"a/b/c", "a/b"},
		{`C:\`, ""},
		{`C:\Users`, `C:\`},
		{`C:\Users\dev`, `C:\Users`},
	}
	for _, tc := range cases {
		if got := parentRemotePath(tc.path); got != tc.parent {
			t.Errorf("parentRemotePath(%q) = %q, want %q", tc.path, got, tc.parent)
		}
	}
	if got := joinRemotePath(".", "repo"); got != "repo" {
		t.Errorf("joinRemotePath(., repo) = %q", got)
	}
	if got := joinRemotePath("/", "etc"); got != "/etc" {
		t.Errorf("joinRemotePath(/, etc) = %q", got)
	}
	if got := joinRemotePath(`C:\Users`, "dev"); got != `C:\Users\dev` {
		t.Errorf("joinRemotePath(C:\\Users, dev) = %q", got)
	}
}
