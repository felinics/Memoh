package patch_test

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

type nativeFiles struct {
	declaredFiles // No individual file calls are available.
	inputs        []string
	result        *patch.Result
	err           error
}

func (f *nativeFiles) ApplyPatch(_ context.Context, input string) (*patch.Result, error) {
	f.inputs = append(f.inputs, input)
	return f.result, f.err
}

func TestNativePatchSentOnce(t *testing.T) {
	t.Parallel()
	files := &nativeFiles{}
	if result, err := patch.Apply(t.Context(), files, "not a patch"); !errors.Is(err, patch.ErrInvalid) || result != nil || len(files.inputs) != 0 {
		t.Fatal("invalid syntax reached the target")
	}
	files.caps = fileops.FileCapabilities{CreateExclusive: true, RenameExclusive: true, ReplacePreservingMode: true, RemoveNonRecursive: true}
	denied := &patch.Result{Changes: []patch.Change{
		{Operation: "add", Status: patch.Rejected},
		{Operation: "move", Status: patch.Unattempted},
		{Operation: "delete", Status: patch.Unattempted},
	}}
	partial := &patch.Result{Changes: []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "move", Status: patch.Conflict, Moved: true},
		{Operation: "delete", Status: patch.Unattempted},
	}}
	unknown := &patch.Result{Changes: slices.Clone(partial.Changes)}
	unknown.Changes[1].Status = patch.Unknown
	conflict := errors.Join(patch.ErrConflict, fileops.ErrRevisionConflict)
	for _, tc := range []struct {
		name     string
		response *patch.Result
		err      error
		want     *patch.Result
		wantErr  error
	}{
		{"denied before dispatch", nil, fs.ErrPermission, denied, fs.ErrPermission},
		{"partial", partial, conflict, partial, conflict},
		{"conflict without error", partial, nil, partial, patch.ErrConflict},
		{"unknown without error", unknown, nil, unknown, fileops.ErrOutcomeUnknown},
		{"rejected without error", denied, nil, denied, fileops.ErrFileIO},
		{"lost reply", nil, fileops.ErrOutcomeUnknown, nil, fileops.ErrOutcomeUnknown},
		{"denied after send", nil, errors.Join(fs.ErrPermission, fileops.ErrOutcomeUnknown), nil, fileops.ErrOutcomeUnknown},
		{"absent reply", nil, nil, nil, fileops.ErrOutcomeUnknown},
		{"other patch", &patch.Result{Changes: partial.Changes[:1]}, nil, nil, fileops.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &nativeFiles{declaredFiles: files.declaredFiles, err: tc.err}
			if tc.response != nil {
				f.result = &patch.Result{Changes: slices.Clone(tc.response.Changes)}
			}
			got, applyErr := patch.Apply(t.Context(), f, edits)
			if !slices.Equal(f.inputs, []string{edits}) || !errors.Is(applyErr, tc.wantErr) || (got == nil) != (tc.want == nil) ||
				got != nil && !slices.Equal(got.Changes, tc.want.Changes) {
				t.Fatalf("native result: %+v, %v; calls: %d", got, applyErr, len(f.inputs))
			}
		})
	}
}

func TestPatchEvidenceRejectsImpossibleChanges(t *testing.T) {
	t.Parallel()
	added := patch.Change{Operation: "add", Status: patch.Applied, Added: 1}
	skipped := patch.Change{Operation: "delete", Status: patch.Unattempted}
	failed := patch.Change{Operation: "update", Status: patch.Conflict}
	for name, changes := range map[string][]patch.Change{
		"empty":                 nil,
		"too many changes":      slices.Repeat([]patch.Change{added}, 65),
		"unknown operation":     {{Operation: "copy", Status: patch.Applied}},
		"unknown status":        {{Operation: "add", Status: "ok"}},
		"no attempt":            {skipped},
		"no failure":            {added, skipped},
		"resumed after failure": {failed, added},
		"gap":                   {added, skipped, failed},
		"skipped before write":  {skipped, added},
		"two failures":          {failed, failed},
		"preflight wrote":       {skipped, {Operation: "move", Status: patch.Conflict, Moved: true}},
		"preflight lost write":  {skipped, {Operation: "move", Status: patch.Unknown}},
		"missing rename":        {{Operation: "move", Status: patch.Applied}},
		"skipped rename":        {failed, {Operation: "move", Status: patch.Unattempted, Moved: true}},
		"unrelated rename":      {{Operation: "add", Status: patch.Applied, Moved: true}},
		"no edit":               {{Operation: "update", Status: patch.Applied}},
		"failed edit":           {{Operation: "update", Status: patch.Unknown, Removed: 1}},
		"add removed lines":     {{Operation: "add", Status: patch.Applied, Removed: 1}},
		"delete added lines":    {{Operation: "delete", Status: patch.Applied, Added: 1}},
		"negative count":        {{Operation: "add", Status: patch.Applied, Added: -1}},
		"overflow":              {{Operation: "update", Status: patch.Applied, Removed: math.MaxInt}},
		"file size":             {{Operation: "delete", Status: patch.Applied, Removed: 1<<20 + 1}},
		"patch size":            slices.Repeat([]patch.Change{{Operation: "add", Status: patch.Applied, Added: 40000}}, 2),
		"source budget":         slices.Repeat([]patch.Change{{Operation: "delete", Status: patch.Applied, Removed: 1 << 20}}, 9),
	} {
		if (&patch.Result{Changes: changes}).Valid() {
			t.Errorf("accepted %s", name)
		}
	}
	var missing *patch.Result
	if missing.Valid() || missing.Matches(edits) {
		t.Fatal("accepted absent result")
	}
}

func TestPatchEvidenceBindsOriginalEdits(t *testing.T) {
	t.Parallel()
	result := &patch.Result{Changes: []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "move", Status: patch.Applied, Moved: true, Added: 1, Removed: 1},
		{Operation: "delete", Status: patch.Applied, Removed: 70000},
	}}
	if patch.Validate(edits) != nil || !result.Matches(strings.ReplaceAll(edits, "\n", "\r\n")) {
		t.Fatal("delete size depends on the original file")
	}
	for _, input := range []string{
		strings.Replace(edits, "+one", "+one\n+two", 1),
		strings.Replace(edits, "-old", "-old\n-older", 1),
		strings.Replace(edits, "*** Delete File: last\n", "", 1),
		strings.Replace(edits, "*** Delete File: last", "*** Add File: last", 1),
		strings.Replace(edits, "*** Move to: target\n", "", 1),
	} {
		if patch.Validate(input) != nil || result.Matches(input) {
			t.Fatal("wrong operation or line count accepted")
		}
	}
	for _, input := range []string{"", "\xff", edits + "\x00", strings.Replace(edits, "first", "../outside", 1), strings.Repeat("x", 1<<20+1)} {
		if patch.Validate(input) == nil || result.Matches(input) {
			t.Fatal("invalid input admitted")
		}
	}
}
