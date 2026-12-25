//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

func TestPipeInputSurvivesUnconfirmedStartAndClosesAtTheProcess(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "initial"
		if retry {
			name = "start reply lost"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			runDaemon(t, srv, t.TempDir())
			awaitRoute(t, srv)
			if retry {
				srv.InterceptSpawn(func(send func() error) error { return errors.Join(send(), errInterrupted) })
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			in := srv.Attempt("sh", "-c", `cat; printf '|eof'`)
			in.Stdin = true
			record, err := srv.API.Launch(srv.Manager(ctx), in)
			if retry {
				if !errors.Is(err, errInterrupted) {
					t.Fatalf("expected lost send, got %v", err)
				}
				srv.Restart(t)
				awaitRoute(t, srv)
				if row, readErr := srv.Lookup(ctx, record.ID.String()); readErr != nil || !row.SpawnMayHaveBeenSent || srv.SpawnCount(record.ID) != 1 {
					t.Fatalf("restarted with an unexpected spawn: %v %v", row, readErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			proc, err := srv.API.BindProcess(record, nil, uuid.NewV7())
			if err != nil {
				t.Fatal(err)
			}
			defer proc.Detach()
			const input = "hello\x00world\n"
			if err = proc.SendInput(ctx, []byte(input)); err != nil {
				t.Fatal(err)
			}
			if err = proc.CloseStdin(ctx); err != nil {
				t.Fatal(err)
			}
			if err = proc.CloseStdin(ctx); err != nil {
				t.Fatalf("repeat close: %v", err)
			}
			if err = proc.SendInput(ctx, []byte("late")); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("write after close: %v", err)
			}
			var got strings.Builder
			for out, readErr := range proc.Output(ctx) {
				if readErr != nil {
					t.Fatal(readErr)
				}
				got.Write(out.Data)
			}
			if state, waitErr := proc.Wait(ctx); waitErr != nil || !state.Success() || got.String() != input+"|eof" {
				t.Fatalf("output %q, exit %+v, error %v", got.String(), state, waitErr)
			}
		})
	}
}
