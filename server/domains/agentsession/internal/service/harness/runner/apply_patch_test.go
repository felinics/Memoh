package runner

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const addPatch = `*** Begin Patch
*** Add File: private.txt
+private text
*** End Patch`

func TestPatchToolIsNotAnExecution(t *testing.T) {
	t.Parallel()
	tool := patchTool()
	const schema = `{"type":"object","properties":{"patch":{"type":"string","minLength":1},"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line intent in the conversation's language. Describe what this patch changes; do not copy patch text, include secrets, or claim success."}},"required":["patch","name"],"additionalProperties":false}`
	if tool.Name != "apply_patch" || !domain.JSONValuesEqualLossless(tool.Parameters, []byte(schema)) {
		t.Fatalf("unexpected patch schema: %s", tool.Parameters)
	}
	if !strings.Contains(tool.Description, "1048576 UTF-8 bytes") || !strings.Contains(tool.Description, "no NUL") {
		t.Fatalf("missing patch byte or text constraints: %s", tool.Description)
	}
	args, err := json.Marshal(map[string]string{"name": "Add target file", "patch": addPatch})
	if err != nil {
		t.Fatal(err)
	}
	call := pendingExecution(domain.PendingCallKindApplyPatch, string(args))
	if _, ok := reserveExecution(call, time.Now()); ok || len(collectOrdinaryPendingTools([]domain.PendingToolCall{call})) != 0 {
		t.Fatal("routed patch through execution or unsupported-tool batching")
	}
	call.WorkspaceID, call.DispatchID = testWorkspace, "dispatch"
	state := domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, 1, nil)
	if call.Validate() != nil || call.IsAwaitCall() || call.RequiresExecutionOrigin() || state.Stage != domain.StateStageToolPending ||
		state.CanPark(true) || needsRecovery(state, false) || needsRecovery(state, true) {
		t.Fatal("bound patch must settle before inference without a wait or resume")
	}
	visible := turnview.VisibleCall(call)
	if visible.ArgumentsJSON != string(call.Arguments) || visible.Title != "Add target file" {
		t.Fatal("lost authorized session arguments")
	}
	for _, index := range []int64{0, 1} {
		if index != 0 {
			visible.ResultJSON = string(patchOutcome(addPatch, nil, nil).Output)
			visible.IsError = true
		}
		frame, err := turnview.EncodeFrame(op.Event{CommitIndex: index, Content: visible})
		if err != nil || !bytes.Contains(frame, []byte("private")) || !bytes.Contains(frame, []byte(call.InstanceID)) ||
			!bytes.Contains(frame, []byte(tool.Name)) || !bytes.Contains(frame, []byte("Add target file")) || (index != 0 && !bytes.Contains(frame, []byte("unknown"))) {
			t.Fatal("invalid patch event or missing patch arguments")
		}
	}
}

func TestPatchSettlementPreservesOrderedEvidence(t *testing.T) {
	t.Parallel()
	const edits = `*** Begin Patch
*** Add File: private.txt
+private text
*** Update File: before.txt
*** Move to: after.txt
@@
-before
+after
*** Delete File: old.txt
*** End Patch`
	added := patch.Change{Operation: "add", Status: patch.Applied, Added: 1}
	move := patch.Change{Operation: "move", Status: patch.Conflict, Moved: true}
	skipped := patch.Change{Operation: "delete", Status: patch.Unattempted}
	operationErrors := []error{
		apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "private denial"),
		workspace.ErrOutcomeUnknown,
		errors.New("private diagnostic"),
	}
	for _, tc := range []struct {
		input   string
		changes []patch.Change
		wantErr bool
	}{
		{addPatch, []patch.Change{added}, false},
		{addPatch, []patch.Change{{Operation: "add", Status: patch.Unknown}}, true},
		{edits, []patch.Change{added, move, skipped}, true},
		{edits, []patch.Change{{Operation: "add", Status: patch.Unattempted}, {Operation: "move", Status: patch.Rejected}, skipped}, true},
	} {
		result := &patch.Result{Changes: tc.changes}
		got := patchOutcome(tc.input, result, nil)
		var report patchReport
		if got.IsError != tc.wantErr || json.Unmarshal(got.Output, &report, json.RejectUnknownMembers(true)) != nil ||
			(report.Error != "") != tc.wantErr || !slices.Equal(report.Changes, tc.changes) || report.Status != "" || bytes.Contains(got.Output, []byte("private")) {
			t.Fatalf("missing or unsafe patch evidence for %+v", tc.changes)
		}
		for _, field := range []string{"operation", "status", "moved", "added", "removed"} {
			if bytes.Count(got.Output, []byte(`"`+field+`":`)) != len(tc.changes) {
				t.Fatalf("missing per-operation %q", field)
			}
		}
		// An operation error withholds even a matching result, just as it does over RPC.
		for _, err := range operationErrors {
			withheld := patchOutcome(tc.input, result, err)
			var unknown patchReport
			if !withheld.IsError || json.Unmarshal(withheld.Output, &unknown, json.RejectUnknownMembers(true)) != nil ||
				unknown.Status != patch.Unknown || unknown.Changes == nil || len(unknown.Changes) != 0 || unknown.Error == "" ||
				bytes.Contains(withheld.Output, []byte("private")) || bytes.Contains(withheld.Output, []byte(err.Error())) {
				t.Fatalf("operation error %T must report unknown without diagnostics or patch evidence for %+v", err, tc.changes)
			}
		}
	}
}

func TestPatchSettlementRequiresMatchingEvidence(t *testing.T) {
	t.Parallel()
	added := patch.Change{Operation: "add", Status: patch.Applied, Added: 1}
	for _, result := range []*patch.Result{
		nil,
		{},
		{Changes: []patch.Change{{Operation: "delete", Status: patch.Applied}}},
		{Changes: []patch.Change{{Operation: "add", Status: patch.Applied, Added: 2}}},
		{Changes: []patch.Change{added, added}},
		{Changes: []patch.Change{{Operation: "add", Status: patch.Applied, Added: 1, Moved: true}}},
		{Changes: []patch.Change{{Operation: "add", Status: patch.Applied, Added: 1, Removed: 1}}},
		{Changes: []patch.Change{{Operation: "add", Status: patch.Conflict, Added: 1}}},
		{Changes: []patch.Change{{Operation: "add", Status: "private"}}},
	} {
		got := patchOutcome(addPatch, result, nil)
		var report patchReport
		if !got.IsError || json.Unmarshal(got.Output, &report, json.RejectUnknownMembers(true)) != nil || report.Status != patch.Unknown ||
			report.Error == "" || report.Changes == nil || len(report.Changes) != 0 {
			t.Fatal("accepted missing, mismatched or inconsistent evidence")
		}
	}
	rejected := rejectedPatch("Invalid apply_patch arguments.")
	var report patchReport
	if !rejected.IsError || json.Unmarshal(rejected.Output, &report) != nil || report.Status != patch.Rejected || report.Changes == nil || len(report.Changes) != 0 {
		t.Fatal("local rejection was not distinct from an uncertain write")
	}
}
