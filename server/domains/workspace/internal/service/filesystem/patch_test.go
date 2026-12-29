package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const projectPatch = "*** Begin Patch\n*** Add File: x\n+one\n*** Delete File: y\n*** End Patch"

func TestNativePatchRequiresWorkspaceAccessBeforeProbing(t *testing.T) {
	t.Parallel()
	apply := func(cause error) (*patch.Result, error) {
		t.Helper()
		checks := 0
		f := &Files{link: struct{ Link }{}, authorize: func(context.Context) error {
			checks++
			return cause
		}}
		result, err := patch.Apply(t.Context(), f, projectPatch)
		if checks != 1 {
			t.Fatalf("expected one workspace check before probing, got %d", checks)
		}
		return result, err
	}
	refusal := shared.Forbidden()
	rejected := []patch.Change{
		{Operation: "add", Status: patch.Rejected},
		{Operation: "delete", Status: patch.Unattempted},
	}
	result, err := apply(refusal)
	if !errors.Is(err, refusal) || !errors.Is(err, fs.ErrPermission) || !result.Matches(projectPatch) || !slices.Equal(result.Changes, rejected) {
		t.Fatalf("rejected patch: result=%v err=%v", result, err)
	}
	result, err = apply(errors.Join(public.ErrOutcomeUnknown, refusal))
	if result != nil || !errors.Is(err, public.ErrOutcomeUnknown) || errors.Is(err, fs.ErrPermission) {
		t.Fatal("reported a definite rejection for an unknown outcome", result, err)
	}
}

func TestPatchAcceptsOnlyDirectoryChainAndText(t *testing.T) {
	t.Parallel()
	req := Request{Action: ApplyPatch, Data: []byte(projectPatch)}
	for _, dirs := range [][]string{nil, {"."}, {"projects", "alpha"}} {
		req.Directories = dirs
		if err := req.Validate(); err != nil || !req.Mutates() {
			t.Fatal("invalid patch binding", dirs, err)
		}
	}
	for _, change := range []func(*Request){
		func(r *Request) { r.Path = "x" },
		func(r *Request) { r.Destination = "y" },
		func(r *Request) { r.Cursor = "cursor" },
		func(r *Request) { r.Mode = 0o600 },
		func(r *Request) { r.Offset = 1 },
		func(r *Request) { r.Limit = 1 },
		func(r *Request) { r.Data = nil },
		func(r *Request) { r.Data = []byte{0xff} },
		func(r *Request) { r.Data = []byte{0} },
		func(r *Request) { r.Directories = []string{""} },
	} {
		other := req
		change(&other)
		if !errors.Is(other.Validate(), fs.ErrInvalid) {
			t.Fatal("accepted an invalid patch request")
		}
	}
	req.Data = make([]byte, MaxBytes+1)
	if !errors.Is(req.Validate(), public.ErrFileLimit) {
		t.Fatal("unbounded patch text")
	}
}

func TestPatchPreservesPartialEvidenceAndFileCause(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status      patch.Status
		cause, want error
	}{
		{patch.Conflict, nil, patch.ErrConflict},
		{patch.Conflict, public.ErrRevisionConflict, patch.ErrConflict},
		{patch.Conflict, fs.ErrNotExist, patch.ErrConflict},
		{patch.Rejected, fs.ErrInvalid, patch.ErrInvalid},
		{patch.Rejected, public.ErrFileLimit, public.ErrFileLimit},
		{patch.Rejected, fs.ErrPermission, fs.ErrPermission},
		{patch.Unknown, public.ErrOutcomeUnknown, public.ErrOutcomeUnknown},
	} {
		r := Result{Patch: &patch.Result{Changes: []patch.Change{
			{Operation: "add", Status: patch.Applied, Added: 1},
			{Operation: "delete", Status: tc.status},
		}}, PatchError: tc.cause}
		got, err := r.patchReply(projectPatch, nil)
		if err != nil || got.Patch != r.Patch || !errors.Is(got.PatchError, tc.want) || tc.cause != nil && !errors.Is(got.PatchError, tc.cause) {
			t.Fatalf("status=%v cause=%v reply=%v err=%v", tc.status, tc.cause, got, err)
		}
	}
	good := &patch.Result{Changes: []patch.Change{{Operation: "add", Status: patch.Applied, Added: 1}, {Operation: "delete", Status: patch.Applied}}}
	for _, r := range []Result{{}, {Patch: good, Path: "x"}, {Patch: good, PatchError: fs.ErrInvalid}, {Patch: &patch.Result{Changes: good.Changes[:1]}}} {
		if got, err := r.patchReply(projectPatch, nil); !errors.Is(err, public.ErrOutcomeUnknown) || got.Patch != nil {
			t.Fatal("delivered unrelated or invalid evidence", got, err)
		}
	}
}
