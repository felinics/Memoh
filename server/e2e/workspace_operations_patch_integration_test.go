//go:build linux || darwin

package e2e_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
)

func TestWorkspaceOperationAppliesPatch(t *testing.T) {
	// Both projects have the same inputs. Only the daemon can discover that
	// the second edit targets binary data. Preflight must prevent the first.
	const rejected = `*** Begin Patch
*** Add File: unexpected
+must not be written
*** Delete File: diagnostic
*** End Patch`
	const accepted = `*** Begin Patch
*** Update File: result
*** Move to: verified
@@
-pending
+passed
*** Add File: check.sh
+set -eu
+test ! -e unexpected
+test ! -e result
+cat verified
+cat diagnostic >&2
*** End Patch`
	tail := rand.Text() + "\n"
	before, after := "pending\n"+tail, "passed\n"+tail
	diagnostic := "diagnostic:\x00" + rand.Text()
	merged := after + diagnostic
	model := &workspaceOperationModel{
		t: t, answer: "Project check passed.",
		startArgs: `{"script":"stty -opost; printf x >> starts; sh check.sh","name":"check","tty":true}`,
		steps: []workspaceOperationStep{
			{
				name: "apply_patch", patch: rejected, isError: true,
				patchResult: `{"changes":[
					{"operation":"add","status":"unattempted","moved":false,"added":0,"removed":0},
					{"operation":"delete","status":"rejected","moved":false,"added":0,"removed":0}]}`,
			},
			{
				name: "apply_patch", patch: accepted,
				patchResult: `{"changes":[
					{"operation":"move","status":"applied","moved":true,"added":1,"removed":1},
					{"operation":"add","status":"applied","moved":false,"added":5,"removed":0}]}`,
			},
			{
				name: "spawn_script", exitCode: new(int32(0)),
				stdout: workspaceOperationRange{Data: base64.StdEncoding.EncodeToString([]byte(merged)), Encoding: "base64", NextOffset: int64(len(merged)), EOF: true},
			},
		},
	}
	project, other := runWorkspaceOperation(t, model, before, diagnostic)
	checkPatchProject(t, other, map[string]string{"result": before, "diagnostic": diagnostic})
	checkPatchProject(t, project, map[string]string{
		"verified": after, "diagnostic": diagnostic, "starts": "x",
		"check.sh": "set -eu\ntest ! -e unexpected\ntest ! -e result\ncat verified\ncat diagnostic >&2\n",
	})
}

func TestWorkspaceOperationLosesPatchReply(t *testing.T) {
	// This edit would also succeed a second time, leaving a second marker.
	const input = `*** Begin Patch
*** Update File: result
@@
 anchor
+edit-once
*** End Patch`
	model := &workspaceOperationModel{
		t: t, answer: "Patch outcome unknown.", losePatchReply: true,
		steps: []workspaceOperationStep{{
			name: "apply_patch", patch: input, isError: true,
			patchResult: `{"changes":[],"status":"unknown"}`,
		}},
	}
	const before = "anchor\n"
	diagnostic := rand.Text()
	project, other := runWorkspaceOperation(t, model, before, diagnostic)
	checkPatchProject(t, project, map[string]string{"result": before + "edit-once\n", "diagnostic": diagnostic})
	checkPatchProject(t, other, map[string]string{"result": before, "diagnostic": diagnostic})
}

func checkPatchProject(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(files) {
		t.Fatalf("expected %d project entries, got %d: %v", len(files), len(entries), err)
	}
	for name, want := range files {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("wrong project content for %s: %v", name, err)
		}
	}
}

// Only the worker uses this endpoint. Let the authenticated connector finish
// the real request, then break HTTP before any response reaches the worker.
func loseWorkspacePatchReply(t *testing.T, connector http.Handler) string {
	t.Helper()
	var attempts atomic.Int32
	t.Cleanup(func() {
		if n := attempts.Load(); n != 1 {
			t.Errorf("expected one patch request and no retry, got %d", n)
		}
	})
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == operationsv1connect.WorkspaceOperationsServiceWorkspaceCapabilitiesProcedure {
			connector.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != operationsv1connect.WorkspaceOperationsServiceApplyPatchProcedure {
			t.Errorf("unexpected operation during patch dispatch: %s", r.URL.Path)
			panic(http.ErrAbortHandler)
		}
		attempts.Add(1)
		reply := httptest.NewRecorder()
		connector.ServeHTTP(reply, r)
		if reply.Code != http.StatusOK || reply.Body.Len() == 0 {
			t.Errorf("expected a completed patch reply before disconnect, status %d", reply.Code)
		}
		panic(http.ErrAbortHandler)
	}))
	server.Start()
	return server.URL
}

// Compare the complete receipt, including zero counts and false flags. No
// execution fields, filenames or patch text belong in the result.
func (s workspaceOperationStep) checkPatch(raw string) string {
	var fields map[string]jsontext.Value
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return "invalid patch result JSON"
	}
	if s.isError {
		var message string
		if json.Unmarshal(fields["error"], &message) != nil || message == "" ||
			strings.Contains(message, "diagnostic") || strings.Contains(message, "edit-once") || strings.Contains(message, "***") {
			return "missing or unsanitized patch error"
		}
		delete(fields, "error")
	}
	data, err := json.Marshal(fields)
	got, want := jsontext.Value(data), jsontext.Value(s.patchResult)
	if err != nil || got.Canonicalize() != nil || want.Canonicalize() != nil || !slices.Equal(got, want) {
		return "wrong patch evidence or unexpected extra fields"
	}
	return ""
}
