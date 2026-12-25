package linktest

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type checkedRevocations struct {
	link.RedisRoutes
	ready   <-chan struct{}
	checked chan<- domain.CredentialID
}

func (w checkedRevocations) WatchRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID, check func(context.Context)) error {
	if w.ready != nil {
		select {
		case <-w.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return w.RedisRoutes.WatchRevocation(ctx, tenant, workspace, id, func(signalCtx context.Context) {
		check(signalCtx)
		select {
		case w.checked <- id:
		case <-ctx.Done():
		}
	})
}

// NewWithDelayedSubscription waits for ready before the first holder subscribes.
func NewWithDelayedSubscription(t *testing.T, client *redis.Client, ready <-chan struct{}) *Server {
	t.Helper()
	return newServer(t, nil, client, ready)
}

// BlockCredentialReads holds up checks in the test database until the caller releases them.
func (s *Server) BlockCredentialReads(t *testing.T) func() {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.OpenSuperuser(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `LOCK TABLE public.ws_workspace_credentials IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// WaitForBlockedCredentialRead observes an actual query blocked behind the
// test's table lock, without relying on how fast the daemon or database is.
func (s *Server) WaitForBlockedCredentialRead(t *testing.T) {
	t.Helper()
	conn := s.db.OpenSuperuser(t)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var waiting bool
		if err := conn.QueryRow(t.Context(), `SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_locks AS l
			JOIN pg_catalog.pg_database AS d ON d.oid = l.database
			JOIN pg_catalog.pg_class AS c ON c.oid = l.relation
			WHERE d.datname = current_database() AND c.relname = 'ws_workspace_credentials'
			AND l.mode = 'AccessShareLock' AND NOT l.granted
		)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no credential read was blocked")
		}
	}
}
