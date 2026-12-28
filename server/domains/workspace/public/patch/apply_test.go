package patch_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const moveEdit = `*** Update File: source
*** Move to: target
@@
-old
+new
`

const edits = "*** Begin Patch\n*** Add File: first\n+one\n" + moveEdit + "*** Delete File: last\n*** End Patch"

type entry struct {
	text string
	mode fs.FileMode
}

type project struct {
	public.FileSystem // Unexpected operations, including Rename and RemoveAll, panic.
	files             map[string]entry
	beforeRead        func(string) error
	replace           func(string, entry) error
	beforeExclusive   func(string)
	afterMove         func()
}

func (p project) Stat(_ context.Context, name string) (public.FileInfo, error) {
	f, ok := p.files[name]
	if !ok {
		return public.FileInfo{}, fs.ErrNotExist
	}
	return public.FileInfo{Mode: f.mode, Size: int64(len(f.text))}, nil
}

func (p project) ReadFile(_ context.Context, name string) ([]byte, error) {
	if p.beforeRead != nil {
		if err := p.beforeRead(name); err != nil {
			return nil, err
		}
	}
	f, ok := p.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if !f.mode.IsRegular() {
		return nil, public.ErrUnsupported
	}
	return []byte(f.text), nil
}

func (p project) WriteFile(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	f := entry{string(data), mode}
	if p.replace != nil {
		return p.replace(name, f)
	}
	p.files[name] = f
	return nil
}

func (p project) CreateExclusive(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	if !p.available(name) {
		return fs.ErrExist
	}
	p.files[name] = entry{string(data), mode}
	return nil
}

func (p project) RenameExclusive(_ context.Context, from, to string) error {
	if !p.available(to) {
		return fs.ErrExist
	}
	p.files[to] = p.files[from]
	delete(p.files, from)
	if p.afterMove != nil {
		p.afterMove()
	}
	return nil
}

func (p project) Remove(_ context.Context, name string) error {
	delete(p.files, name)
	return nil
}

func (p project) available(name string) bool {
	if p.beforeExclusive != nil {
		p.beforeExclusive(name)
	}
	_, exists := p.files[name]
	return !exists
}

func TestApplyWithBasicFiles(t *testing.T) {
	t.Parallel()
	p := project{files: map[string]entry{
		"config":   {"old\r\n", 0o640},
		"script":   {"run", 0o751},
		"obsolete": {"one\ntwo", 0o600},
	}}
	const input = `*** Begin Patch
*** Add File: readme
+hello
*** Update File: config
@@
-old
+new
*** Update File: script
*** Move to: start
@@
-run
+go
*** Delete File: obsolete
*** End Patch`
	result, err := patch.Apply(t.Context(), p, input)
	want := []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "update", Status: patch.Applied, Added: 1, Removed: 1},
		{Operation: "move", Status: patch.Applied, Moved: true, Added: 1, Removed: 1},
		{Operation: "delete", Status: patch.Applied, Removed: 2},
	}
	if err != nil || !result.Valid() || !result.Matches(input) || !slices.Equal(result.Changes, want) {
		t.Fatal(result, err)
	}
	if !maps.Equal(p.files, map[string]entry{
		"readme": {"hello\n", 0o644},
		"config": {"new\r\n", 0o640},
		"start":  {"go", 0o751},
	}) {
		t.Fatal(p.files)
	}
}

func TestApplyStopsAtObservableChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		changed    entry
		moved      bool
	}{
		{"bytes", "src/file", entry{"new", 0o600}, false},
		{"permissions", "src/file", entry{"old", 0o700}, false},
		{"file link", "src/file", entry{"old", fs.ModeSymlink | 0o600}, false},
		{"parent link", "src", entry{mode: fs.ModeSymlink}, false},
		{"destination parent link", "dst", entry{mode: fs.ModeSymlink}, false},
		{"edit after move", "dst/file", entry{"new", 0o600}, true},
		{"permissions after move", "dst/file", entry{"old", 0o700}, true},
		{"parent link after move", "dst", entry{mode: fs.ModeSymlink}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := project{files: map[string]entry{
				"src":      {mode: fs.ModeDir},
				"dst":      {mode: fs.ModeDir},
				"src/file": {"old", 0o600},
				"last":     {"keep", 0o600},
			}}
			want := maps.Clone(p.files)
			want["first"] = entry{"done\n", 0o644}
			if tc.moved {
				p.afterMove = func() { p.files[tc.path] = tc.changed }
				want["dst/file"] = want["src/file"]
				delete(want, "src/file")
			} else {
				p.beforeExclusive = func(name string) {
					if name == "first" {
						p.files[tc.path] = tc.changed
					}
				}
			}
			want[tc.path] = tc.changed
			const input = `*** Begin Patch
*** Add File: first
+done
*** Update File: src/file
*** Move to: dst/file
@@
-old
+patched
*** Delete File: last
*** End Patch`
			result, err := patch.Apply(t.Context(), p, input)
			changes := []patch.Change{
				{Operation: "add", Status: patch.Applied, Added: 1},
				{Operation: "move", Status: patch.Conflict, Moved: tc.moved},
				{Operation: "delete", Status: patch.Unattempted},
			}
			if !errors.Is(err, patch.ErrConflict) || result == nil || !slices.Equal(result.Changes, changes) || !maps.Equal(p.files, want) {
				t.Fatal(result, err, p.files)
			}
		})
	}
}

func TestApplyDoesNotReplaceALateDestination(t *testing.T) {
	t.Parallel()
	for op, body := range map[string]string{
		"add":  "*** Add File: target\n+new",
		"move": "*** Update File: source\n*** Move to: target",
	} {
		t.Run(op, func(t *testing.T) {
			p := project{files: map[string]entry{"source": {"original", 0o700}}}
			want := maps.Clone(p.files)
			want["target"] = entry{"editor", 0o600}
			attempts := 0
			p.beforeExclusive = func(name string) {
				attempts++
				p.files[name] = want["target"]
			}
			result, err := patch.Apply(t.Context(), p, "*** Begin Patch\n"+body+"\n*** End Patch")
			changes := []patch.Change{{Operation: op, Status: patch.Conflict}}
			if !errors.Is(err, fs.ErrExist) || !errors.Is(err, patch.ErrConflict) || result == nil || !slices.Equal(result.Changes, changes) {
				t.Fatal(result, err)
			}
			if attempts != 1 || !maps.Equal(p.files, want) {
				t.Fatal(attempts, p.files)
			}
		})
	}
}

func TestApplyPreflightsTheWholePatch(t *testing.T) {
	t.Parallel()
	original := entry{"old", 0o600}
	changed := entry{"longer", 0o600}
	for _, tc := range []struct {
		name             string
		lastAtRead       *entry
		readErr, wantErr error
		status           patch.Status
	}{
		{"missing file", nil, nil, fs.ErrNotExist, patch.Conflict},
		{"size changed during read", &changed, nil, patch.ErrConflict, patch.Conflict},
		{"read denied", &original, fs.ErrPermission, fs.ErrPermission, patch.Rejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := project{files: map[string]entry{"source": {"old", 0o750}}}
			want := maps.Clone(p.files)
			if tc.lastAtRead != nil {
				p.files["last"], want["last"] = original, *tc.lastAtRead
				p.beforeRead = func(name string) error {
					if name == "last" {
						p.files[name] = *tc.lastAtRead
						return tc.readErr
					}
					return nil
				}
			}
			result, err := patch.Apply(t.Context(), p, edits)
			changes := []patch.Change{
				{Operation: "add", Status: patch.Unattempted},
				{Operation: "move", Status: patch.Unattempted},
				{Operation: "delete", Status: tc.status},
			}
			if !errors.Is(err, tc.wantErr) || errors.Is(err, patch.ErrConflict) != (tc.status == patch.Conflict) ||
				!result.Valid() || !result.Matches(edits) || !slices.Equal(result.Changes, changes) || !maps.Equal(p.files, want) {
				t.Fatalf("preflight: %+v, %v; files: %v, want %v", result, err, p.files, want)
			}
		})
	}
}

func TestApplyStopsAfterInterruptedWriteOnMovedFile(t *testing.T) {
	t.Parallel()
	original := entry{"old", 0o750}
	replacement := entry{"new", 0o750}
	for _, tc := range []struct {
		name     string
		afterAdd bool
		err      error
		status   patch.Status
		target   entry
	}{
		{"conflict", false, public.ErrRevisionConflict, patch.Conflict, entry{"editor", 0o600}},
		{"denied", false, fs.ErrPermission, patch.Rejected, original},
		{"lost reply", false, public.ErrOutcomeUnknown, patch.Unknown, replacement},
		{"denied after add", true, fs.ErrPermission, patch.Rejected, original},
		{"lost reply after add", true, public.ErrOutcomeUnknown, patch.Unknown, replacement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := project{files: map[string]entry{"source": original}}
			writes := 0
			p.replace = func(path string, data entry) error {
				writes++
				if path != "target" || data != replacement {
					t.Fatalf("unexpected replacement: %s %+v", path, data)
				}
				switch {
				case errors.Is(tc.err, public.ErrRevisionConflict):
					p.files[path] = entry{"editor", 0o600}
				case errors.Is(tc.err, public.ErrOutcomeUnknown):
					p.files[path] = data // Only the reply was lost.
				}
				return tc.err
			}
			input := "*** Begin Patch\n" + moveEdit + "*** Add File: last\n+never\n*** End Patch"
			want := map[string]entry{"target": tc.target}
			move := patch.Change{Operation: "move", Status: tc.status, Moved: true}
			changes := []patch.Change{move, {Operation: "add", Status: patch.Unattempted}}
			if tc.afterAdd {
				input = edits
				p.files["last"] = entry{"a\nb", 0o600}
				want["first"], want["last"] = entry{"one\n", 0o644}, p.files["last"]
				changes = []patch.Change{{Operation: "add", Status: patch.Applied, Added: 1}, move, {Operation: "delete", Status: patch.Unattempted}}
			}
			result, err := patch.Apply(t.Context(), p, input)
			if !errors.Is(err, tc.err) || errors.Is(err, patch.ErrConflict) != (tc.status == patch.Conflict) ||
				!result.Valid() || !result.Matches(input) || !slices.Equal(result.Changes, changes) || writes != 1 || !maps.Equal(p.files, want) {
				t.Fatalf("result=%+v err=%v writes=%d files=%v, want %v", result, err, writes, p.files, want)
			}
			if result.Matches(strings.Replace(input, "@@\n-old\n+new\n", "", 1)) {
				t.Fatal("a completed rename cannot fail without a subsequent edit")
			}
			if tc.afterAdd && tc.status == patch.Rejected {
				data, marshalErr := json.Marshal(result)
				const evidence = `{"changes":[{"operation":"add","status":"applied","moved":false,"added":1,"removed":0},{"operation":"move","status":"rejected","moved":true,"added":0,"removed":0},{"operation":"delete","status":"unattempted","moved":false,"added":0,"removed":0}]}`
				if marshalErr != nil || string(data) != evidence {
					t.Fatalf("unexpected model evidence: %s, %v", data, marshalErr)
				}
			}
		})
	}
}
