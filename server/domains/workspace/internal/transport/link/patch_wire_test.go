package link

import (
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"uuid"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const patchInput = "*** Begin Patch\n*** Add File: first\n+one\n*** Update File: second\n*** Move to: third\n@@\n-old\n+new\n*** Delete File: last\n*** End Patch"

func TestPatchWirePreservesWholeRequest(t *testing.T) {
	t.Parallel()
	for _, dirs := range [][]string{nil, {"project"}, {"project", "src"}} {
		r := files.Request{Action: files.ApplyPatch, Data: []byte(patchInput), Directories: dirs, AccessRevision: 4}
		wire, err := encodeFileRequest(r)
		if err != nil || wire.GetId() == "" || wire.GetApplyPatch().GetPatch() != patchInput || !slices.Equal(wire.GetDirectories(), dirs) {
			t.Fatalf("patch did not reach the selected directory chain: %v", err)
		}
		if !reflect.DeepEqual(decodeFileRequest(wire, 4), &r) {
			t.Fatal("forwarding changed the patch request")
		}
	}
	for _, bad := range []files.Request{
		{},
		{Data: []byte{0xff}},
		{Data: []byte{'a', 0}},
		{Data: []byte(strings.Repeat("a", files.MaxBytes+1))},
		{Path: "other", Data: []byte(patchInput)},
		{Destination: "other", Data: []byte(patchInput)},
		{Mode: 0o700, Data: []byte(patchInput)},
		{Limit: 1, Data: []byte(patchInput)},
	} {
		bad.Action = files.ApplyPatch
		if req, err := encodeFileRequest(bad); req != nil || err == nil {
			t.Fatal("accepted a malformed or lossy patch request")
		}
	}
}

func TestHolderPreservesPatchEvidenceAndCause(t *testing.T) {
	t.Parallel()
	call := holderCall{
		Access:  clientExecutionAccess(uuid.NewV7(), 0),
		Payload: holderFile{Request: files.Request{Action: files.ApplyPatch, Data: []byte(patchInput), Directories: []string{"project", "src"}}},
	}
	for _, tc := range []struct {
		status patch.Status
		cause  error
	}{
		{patch.Applied, nil},
		{patch.Conflict, nil},
		{patch.Conflict, public.ErrRevisionConflict},
		{patch.Conflict, fs.ErrExist},
		{patch.Conflict, fs.ErrNotExist},
		{patch.Unknown, public.ErrOutcomeUnknown},
		{patch.Rejected, fs.ErrInvalid},
		{patch.Rejected, fs.ErrPermission},
		{patch.Rejected, public.ErrFileLimit},
		{patch.Rejected, public.ErrFileIO},
		{patch.Rejected, public.ErrUnsupported},
	} {
		changes := []patch.Change{
			{Operation: "add", Status: patch.Applied, Added: 1},
			{Operation: "move", Status: tc.status, Moved: true},
			{Operation: "delete", Status: patch.Unattempted},
		}
		if tc.status == patch.Applied {
			changes[1].Added, changes[1].Removed = 1, 1
			changes[2].Status, changes[2].Removed = patch.Applied, 3
		}
		requireHolderRoundTrip(t, call, holderReply{File: files.Result{Patch: &patch.Result{Changes: changes}, PatchError: tc.cause}})
	}
}

func TestPatchWireRejectsMixedAndUnmatchedEvidence(t *testing.T) {
	t.Parallel()
	keys := forwardingKeys(t)
	binding := callBinding(public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2})
	req := files.Request{Action: files.ApplyPatch, Data: []byte(patchInput)}
	call := holderCall{ID: uuid.NewV7(), Payload: holderFile{Request: req}}
	valid := &linkv1.FileSystemReply{Id: call.ID.String(), Status: linkv1.FileStatus_FILE_STATUS_OK, Patch: &linkv1.FilePatchResult{
		Changes: []*linkv1.FilePatchChange{
			{Operation: "add", Status: "applied", Added: 1}, {Operation: "move", Status: "conflict", Moved: true}, {Operation: "delete", Status: "unattempted"},
		},
	}}
	if out, err := decodeFileReply(req, valid); err != nil || out.Patch == nil || !out.Patch.Changes[1].Moved {
		t.Fatal("missing move evidence on conflict")
	}
	for _, action := range []files.Action{files.Readlink, files.Write} {
		if _, err := decodeFileReply(files.Request{Action: action}, valid); err == nil {
			t.Fatalf("accepted a patch as a %s reply", action)
		}
	}
	for name, alter := range map[string]func(*linkv1.FileSystemReply){
		"missing":        func(r *linkv1.FileSystemReply) { r.Patch = nil },
		"revision":       func(r *linkv1.FileSystemReply) { r.Revision = "v" },
		"data":           func(r *linkv1.FileSystemReply) { r.Data = []byte("other") },
		"path":           func(r *linkv1.FileSystemReply) { r.Path = "other" },
		"outer error":    func(r *linkv1.FileSystemReply) { r.Status = linkv1.FileStatus_FILE_STATUS_CONFLICT },
		"wrong cause":    func(r *linkv1.FileSystemReply) { r.Patch.Failure = linkv1.FileStatus_FILE_STATUS_DENIED },
		"unknown cause":  func(r *linkv1.FileSystemReply) { r.Patch.Failure = 999 },
		"wrong count":    func(r *linkv1.FileSystemReply) { r.Patch.Changes[0].Added++ },
		"wrong order":    func(r *linkv1.FileSystemReply) { r.Patch.Changes[2].Operation = "add" },
		"missing change": func(r *linkv1.FileSystemReply) { r.GetPatch().Changes = r.GetPatch().GetChanges()[:2] },
		"unknown field": func(r *linkv1.FileSystemReply) {
			r.GetPatch().GetChanges()[0].ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			wire := proto.CloneOf(valid)
			alter(wire)
			if got, err := decodeFileReply(req, wire); got.Patch != nil || !errors.Is(err, public.ErrOutcomeUnknown) {
				t.Fatalf("invalid daemon reply: %v", err)
			}
			sealed, err := sealPayload(keys, &forwardingv1.Reply{Result: &forwardingv1.Reply_File{File: wire}}, call.replyBinding(binding))
			if err != nil {
				t.Fatal(err)
			}
			got, err := openReply(keys, call, sealed, binding)
			if got.File.Patch != nil || err == nil && !errors.Is(got.result(), public.ErrOutcomeUnknown) {
				t.Fatal("forwarded reply disclosed invalid evidence")
			}
		})
	}
}
