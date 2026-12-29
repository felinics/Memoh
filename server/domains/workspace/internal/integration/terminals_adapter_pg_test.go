package integration_test

import (
	"fmt"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func toTestProcessNotif(n terminals.PendingNotification) process.TerminalNotification {
	return process.TerminalNotification{
		TenantID:    n.TenantID,
		WorkspaceID: n.WorkspaceID,
		ExecutionID: n.ExecutionID,
		EventID:     n.EventID,
		RecordedAt:  n.RecordedAt,
		Attempts:    n.Attempts,
	}
}

func testBucketPrefix(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID) string {
	return client.Key("term:") + fmt.Sprintf("{b%02d}:", terminals.Bucket(tenant, ws))
}

func testRecKey(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) string {
	return testBucketPrefix(client, tenant, ws) + tenant.String() + ":" + ws.String() + ":rec:" + id.String()
}

func testDueKey(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID) string {
	return testBucketPrefix(client, tenant, ws) + "due"
}

func testPendingKey(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID) string {
	return testBucketPrefix(client, tenant, ws) + "pending"
}

func testReapKey(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID) string {
	return testBucketPrefix(client, tenant, ws) + "reap"
}

func testNotifyKey(client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) string {
	return testBucketPrefix(client, tenant, ws) + tenant.String() + ":" + ws.String() + ":ntf:" + id.String()
}

// forceTerminalDue moves id's active liveness deadline into the past on Redis TIME.
func forceTerminalDue(t *testing.T, client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) {
	t.Helper()
	ctx := t.Context()
	rc, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recKey := testRecKey(client, tenant, ws, id)
	oldMember, err := rc.Do(ctx, rc.B().Hget().Key(recKey).Field("due_member").Build()).ToString()
	if err != nil {
		t.Fatalf("read due_member: %v", err)
	}
	dueKey := testDueKey(client, tenant, ws)
	if oldMember != "" {
		if err = rc.Do(ctx, rc.B().Zrem().Key(dueKey).Member(oldMember).Build()).Error(); err != nil {
			t.Fatalf("remove old due member: %v", err)
		}
	}
	expiredMs := "00000000000000000001"
	newMember := expiredMs + ":" + tenant.String() + ":" + ws.String() + ":" + id.String()
	if err = rc.Do(ctx, rc.B().Hset().Key(recKey).FieldValue().FieldValue("due_ms", expiredMs).FieldValue("due_member", newMember).Build()).Error(); err != nil {
		t.Fatalf("update due_member: %v", err)
	}
	if err = rc.Do(ctx, rc.B().Zadd().Key(dueKey).ScoreMember().ScoreMember(0, newMember).Build()).Error(); err != nil {
		t.Fatalf("insert expired due member: %v", err)
	}
}

// forcePendingReady rewrites a notification's pending member so the next Sweep/Due claims it immediately.
func forcePendingReady(t *testing.T, client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) {
	t.Helper()
	ctx := t.Context()
	rc, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ntfKey := testNotifyKey(client, tenant, ws, id)
	oldMember, err := rc.Do(ctx, rc.B().Hget().Key(ntfKey).Field("pending_member").Build()).ToString()
	if err != nil {
		t.Fatalf("read pending_member: %v", err)
	}
	pendingKey := testPendingKey(client, tenant, ws)
	if oldMember != "" {
		if err = rc.Do(ctx, rc.B().Zrem().Key(pendingKey).Member(oldMember).Build()).Error(); err != nil {
			t.Fatalf("remove old pending member: %v", err)
		}
	}
	newMember := "00000000000000000001:" + tenant.String() + ":" + ws.String() + ":" + id.String()
	if err = rc.Do(ctx, rc.B().Hset().Key(ntfKey).FieldValue().FieldValue("pending_member", newMember).Build()).Error(); err != nil {
		t.Fatalf("update pending_member: %v", err)
	}
	if err = rc.Do(ctx, rc.B().Zadd().Key(pendingKey).ScoreMember().ScoreMember(0, newMember).Build()).Error(); err != nil {
		t.Fatalf("insert ready pending member: %v", err)
	}
}

// forceTerminalReapDue moves a retained finished/lost execution's reap member into the past.
func forceTerminalReapDue(t *testing.T, client *redis.Client, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) {
	t.Helper()
	ctx := t.Context()
	rc, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recKey := testRecKey(client, tenant, ws, id)
	fields, err := rc.Do(ctx, rc.B().Hmget().Key(recKey).Field("retain_until_ms", "created_us").Build()).AsStrSlice()
	if err != nil || len(fields) != 2 {
		t.Fatalf("read reap fields: %v %v", fields, err)
	}
	reapKey := testReapKey(client, tenant, ws)
	oldMember := fields[0] + ":" + tenant.String() + ":" + ws.String() + ":" + fields[1] + ":" + id.String()
	_ = rc.Do(ctx, rc.B().Zrem().Key(reapKey).Member(oldMember).Build()).Error()
	newMember := "00000000000000000001:" + tenant.String() + ":" + ws.String() + ":" + fields[1] + ":" + id.String()
	if err = rc.Do(ctx, rc.B().Zadd().Key(reapKey).ScoreMember().ScoreMember(0, newMember).Build()).Error(); err != nil {
		t.Fatalf("insert due reap member: %v", err)
	}
}
