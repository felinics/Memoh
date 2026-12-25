//go:build linux || darwin

package e2e_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestMemohdPatchAndRunProject(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	actor := f.actorID
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), authctxtest.Customer(actor, tenant.UUID(), workspace.DefaultOwnerPermissions()...)), 30*time.Second)
	defer cancel()
	reader := authctx.WithContext(ctx, authctxtest.Customer(actor, tenant.UUID(), workspace.PermRead, workspace.PermTeam))
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta"} {
		if err = ws.Files().WriteFile(ctx, name+"/AGENTS.md", []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := ws.WithDir(ctx, filepath.Join(root, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := ws.WithDir(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	files := project.Files()
	if data, readErr := files.ReadFile(reader, "AGENTS.md"); readErr != nil || string(data) != "alpha" {
		t.Fatalf("context %q %v", data, readErr)
	}
	if _, runErr := project.Command("touch", "unexpected").Output(reader); runErr == nil {
		t.Fatal("reader executed command")
	}
	if err = files.WriteFile(ctx, "old.sh", []byte("#!/bin/sh\nprintf old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "config", []byte("header\r\nold\r\nend\r\nold\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "obsolete", []byte("gone"), 0o600); err != nil {
		t.Fatal(err)
	}
	const input = `*** Begin Patch
*** Add File: tests/check.sh
+set -eu
+test "$(./run.sh)" = "new"
+test ! -e obsolete
+test ! -e old.sh
+printf 'passed' > result
*** Update File: old.sh
*** Move to: run.sh
@@
 #!/bin/sh
-printf old
+printf new
*** Update File: config
@@
 header
-old
+first
@@ end
-old
+last
*** End of File
*** Delete File: obsolete
*** End Patch`
	denied, err := patch.Apply(reader, files, input)
	if err == nil || denied == nil || denied.Changes[0].Status != patch.Rejected || denied.Changes[1].Status != patch.Unattempted {
		t.Fatal(denied, err)
	}
	res, err := patch.Apply(ctx, files, input)
	if err != nil || len(res.Changes) != 4 || !res.Changes[1].Moved || res.Changes[2].Added != 2 || res.Changes[3].Removed != 1 {
		t.Fatal(res, err)
	}
	for _, c := range res.Changes {
		if c.Status != patch.Applied || (c.Operation != "delete" && c.Revision == "") {
			t.Fatalf("change: %+v", c)
		}
	}
	if data, readErr := files.ReadFile(ctx, "config"); readErr != nil || string(data) != "header\r\nfirst\r\nend\r\nlast\r\n" {
		t.Fatalf("line endings %q %v", data, readErr)
	}
	if data, readErr := files.ReadFile(ctx, "run.sh"); readErr != nil || string(data) != "#!/bin/sh\nprintf new" {
		t.Fatalf("moved script %q %v", data, readErr)
	}
	if out, runErr := project.Command("sh", "tests/check.sh").CombinedOutput(ctx); runErr != nil {
		t.Fatalf("project check: %q %v", out, runErr)
	}
	if data, readErr := files.ReadFile(reader, "result"); readErr != nil || string(data) != "passed" {
		t.Fatal(string(data), readErr)
	}
	if data, readErr := other.Files().ReadFile(reader, "AGENTS.md"); readErr != nil || string(data) != "beta" {
		t.Fatal(string(data), readErr)
	}
	for _, name := range []string{"beta/result", "alpha/unexpected", "alpha/obsolete"} {
		if _, statErr := os.Stat(filepath.Join(root, name)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", name, statErr)
		}
	}
}
