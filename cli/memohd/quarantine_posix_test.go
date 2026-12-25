//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/statelock"
)

func TestOfflineRequeueRefusesReplacementAfterLock(t *testing.T) {
	for _, name := range []string{".", daemon.StateFile, statelock.FileName} {
		t.Run(name, func(t *testing.T) {
			dir, other, id := privateStateDir(t), privateStateDir(t), "evt_"+rand.Text()
			for _, d := range []string{dir, other} {
				seedQuarantinedEvent(t, d, id)
				quarantineCommand(t, clikit.ExitOK, "list", "--state-dir", d)
			}
			state := openPrivateState(dir)
			if state == nil {
				t.Fatal("private state was refused")
			}
			defer func() { _ = state.root.Close() }()
			lock, err := statelock.AcquireAt(state.root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Release() }()
			first, second := filepath.Join(dir, name), filepath.Join(other, name)
			for _, pair := range [][2]string{{first, dir + ".old"}, {second, first}, {dir + ".old", second}} {
				if err := os.Rename(pair[0], pair[1]); err != nil {
					t.Fatal(err)
				}
			}
			var out, diag bytes.Buffer
			if code := state.operate(t.Context(), lock, id, &out, &diag); code != clikit.ExitConfig || out.Len() != 0 || diag.Len() == 0 {
				t.Fatalf("changed state: exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
			}
			for _, d := range []string{dir, other} {
				st := openEventStore(t, d)
				held, err := st.QuarantinedEvents(t.Context())
				if err != nil || len(held) != 1 || held[0].EventID != id {
					t.Fatalf("quarantine changed: %v %v", held, err)
				}
			}
		})
	}
}
