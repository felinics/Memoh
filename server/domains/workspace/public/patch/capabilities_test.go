package patch_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

type declaredFiles struct {
	public.FileSystem
	caps public.FileCapabilities
}

func (f declaredFiles) FileCapabilities() public.FileCapabilities { return f.caps }

func TestApplyRejectsUnsupportedStepsBeforeFileAccess(t *testing.T) {
	t.Parallel()
	const (
		begin  = "*** Begin Patch\n"
		end    = "*** Add File: last\n+never\n*** End Patch"
		add    = "*** Add File: first\n+new\n"
		update = "*** Update File: source\n@@\n-old\n+new\n"
		move   = "*** Update File: source\n*** Move to: target\n"
	)
	for _, tc := range []struct {
		name, input, first, rejected, last string
		caps                               public.FileCapabilities
	}{
		{"exclusive create", begin + update + add + end, "update", "add", "add", public.FileCapabilities{ReplacePreservingMode: true}},
		{"preserve mode", begin + add + update + end, "add", "update", "add", public.FileCapabilities{CreateExclusive: true}},
		{"exclusive move", begin + add + move + end, "add", "move", "add", public.FileCapabilities{CreateExclusive: true, ReplacePreservingMode: true}},
		{"write after move", edits, "add", "move", "delete", public.FileCapabilities{CreateExclusive: true, RenameExclusive: true, RemoveNonRecursive: true}},
		{"nonrecursive delete", begin + add + "*** Delete File: source\n" + end, "add", "delete", "add", public.FileCapabilities{CreateExclusive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The embedded file system is nil: even a stat would reach the target.
			files := declaredFiles{caps: tc.caps}
			native := &nativeFiles{declaredFiles: files}
			want := []patch.Change{
				{Operation: tc.first, Status: patch.Unattempted},
				{Operation: tc.rejected, Status: patch.Rejected},
				{Operation: tc.last, Status: patch.Unattempted},
			}
			for _, target := range []public.FileSystem{files, native} {
				res, err := patch.Apply(t.Context(), target, tc.input)
				if !errors.Is(err, public.ErrUnsupported) || !res.Matches(tc.input) || !slices.Equal(res.Changes, want) || len(native.inputs) != 0 {
					t.Fatalf("%T: result=%+v err=%v dispatches=%d", target, res, err, len(native.inputs))
				}
			}
		})
	}
}

func TestMoveWithoutEditsDoesNotRequireReplacement(t *testing.T) {
	t.Parallel()
	original := entry{"old", 0o750}
	p := project{files: map[string]entry{"source": original}}
	files := declaredFiles{FileSystem: p, caps: public.FileCapabilities{RenameExclusive: true}}
	res, err := patch.Apply(t.Context(), files, "*** Begin Patch\n*** Update File: source\n*** Move to: target\n*** End Patch")
	want := []patch.Change{{Operation: "move", Status: patch.Applied, Moved: true}}
	if err != nil || res == nil || !slices.Equal(res.Changes, want) || len(p.files) != 1 || p.files["target"] != original {
		t.Fatal(res, err, p.files)
	}
}
