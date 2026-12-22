package redistest_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func newIsolatedPubSubClient(t *testing.T, tr *redistest.TestRedis, admin *redis.Client) (*redis.Client, string) {
	t.Helper()
	rawAdmin, err := admin.Raw(t.Context())
	if err != nil {
		t.Fatalf("admin.Raw: %v", err)
	}
	cfg := tr.NewConfig()
	aclUser := "ps_" + randomACLHex(t, 8)
	aclPass := "ps-" + randomACLHex(t, 12)
	setCmd := rawAdmin.B().AclSetuser().Username(aclUser).Rule(
		"on",
		">"+aclPass,
		"~"+cfg.KeyPrefix+"*",
		"&"+cfg.KeyPrefix+"*",
		"+@all",
	).Build()
	if aclErr := rawAdmin.Do(t.Context(), setCmd).Error(); aclErr != nil {
		t.Fatalf("ACL SETUSER %s: %v", aclUser, aclErr)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = rawAdmin.Do(cleanCtx, rawAdmin.B().AclDeluser().Username(aclUser).Build()).Error()
	})

	cfg.Username = aclUser
	cfg.Password = config.NewSecret(aclPass)
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open(%s): %v", aclUser, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if pingErr := client.Ping(t.Context()); pingErr != nil {
		t.Fatalf("ping %s: %v", aclUser, pingErr)
	}
	return client, aclUser
}

func countPubSubConnsForUser(clientList, aclUser string) int {
	wantToken := "user=" + aclUser
	count := 0
	for line := range strings.SplitSeq(strings.TrimSpace(clientList), "\n") {
		if line == "" {
			continue
		}
		if slices.Contains(strings.Fields(line), wantToken) {
			count++
		}
	}
	return count
}

func waitForNumSub(t *testing.T, admin *redis.Client, wireChannel string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	raw, err := admin.Raw(t.Context())
	if err != nil {
		t.Fatalf("admin.Raw: %v", err)
	}
	for {
		counts, err := raw.Do(t.Context(), raw.B().PubsubNumsub().Channel(wireChannel).Build()).AsIntMap()
		if err != nil {
			t.Fatalf("PUBSUB NUMSUB %q: %v", wireChannel, err)
		}
		if counts[wireChannel] == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("PUBSUB NUMSUB %q = %d, want %d", wireChannel, counts[wireChannel], want)
		}
		select {
		case <-ticker.C:
		case <-t.Context().Done():
			t.Fatalf("canceled waiting for NUMSUB %q == %d", wireChannel, want)
		}
	}
}

func waitNextSignal(t *testing.T, sub *redis.SignalSubscription) redis.Signal {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sig, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("SignalSubscription.Next: %v", err)
	}
	return sig
}

func TestPubSubLive_MultiplexReconnectAndNumSub(t *testing.T) {
	t.Parallel()
	tr := redistest.Connect(t)
	admin := tr.NewClient(t)
	client, aclUser := newIsolatedPubSubClient(t, tr, admin)

	subA, err := client.PubSub().SubscribeSignal(t.Context(), "live:a")
	if err != nil {
		t.Fatalf("SubscribeSignal(a): %v", err)
	}
	defer func() { _ = subA.Close() }()
	subB, err := client.PubSub().SubscribeSignal(t.Context(), "live:b")
	if err != nil {
		t.Fatalf("SubscribeSignal(b): %v", err)
	}
	defer func() { _ = subB.Close() }()

	rawAdmin, err := admin.Raw(t.Context())
	if err != nil {
		t.Fatalf("admin.Raw: %v", err)
	}
	// Redis 8 CLIENT LIST TYPE pubsub filtered by per-test ACL user confirms both channels share ONE Pub/Sub connection.
	list, err := rawAdmin.Do(t.Context(), rawAdmin.B().Arbitrary("CLIENT", "LIST", "TYPE", "pubsub").Build()).ToString()
	if err != nil {
		t.Fatalf("CLIENT LIST TYPE pubsub: %v", err)
	}
	if got := countPubSubConnsForUser(list, aclUser); got != 1 {
		t.Fatalf("expected 1 shared pubsub conn for %s, got %d:\n%s", aclUser, got, list)
	}
	waitForNumSub(t, admin, client.Key("live:a"), 1)
	waitForNumSub(t, admin, client.Key("live:b"), 1)

	// Scoped CLIENT KILL TYPE pubsub USER <aclUser> drops only this test's live Pub/Sub socket; both subscriptions recover automatically.
	if err := rawAdmin.Do(t.Context(), rawAdmin.B().Arbitrary("CLIENT", "KILL", "TYPE", "pubsub", "USER", aclUser).Build()).Error(); err != nil {
		t.Fatalf("CLIENT KILL TYPE pubsub USER %s: %v", aclUser, err)
	}
	if sig := waitNextSignal(t, subA); !sig.Reconnected || sig.Messages != 0 {
		t.Fatalf("subA reconnect signal = %+v, want {0 true}", sig)
	}
	if sig := waitNextSignal(t, subB); !sig.Reconnected || sig.Messages != 0 {
		t.Fatalf("subB reconnect signal = %+v, want {0 true}", sig)
	}
	if err := client.Publish(t.Context(), "live:a", "post-reconnect"); err != nil {
		t.Fatalf("Publish post-reconnect: %v", err)
	}
	if sig := waitNextSignal(t, subA); sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("subA live signal = %+v, want {1 false}", sig)
	}

	_ = subA.Close()
	waitForNumSub(t, admin, client.Key("live:a"), 0)
	waitForNumSub(t, admin, client.Key("live:b"), 1)
}

func TestPubSubLive_PrefixIsolationAndConcurrentChurn(t *testing.T) {
	t.Parallel()
	tr := redistest.Connect(t)
	admin := tr.NewClient(t)
	clientA, userA := newIsolatedPubSubClient(t, tr, admin)
	clientB := tr.NewClient(t)

	subA, err := clientA.PubSub().SubscribeSignal(t.Context(), "events")
	if err != nil {
		t.Fatalf("SubscribeSignal(clientA): %v", err)
	}
	subB, err := clientB.PubSub().SubscribeSignal(t.Context(), "events")
	if err != nil {
		t.Fatalf("SubscribeSignal(clientB): %v", err)
	}
	defer func() { _ = subB.Close() }()

	for i := range 3 {
		if pubErr := clientA.Publish(t.Context(), "events", fmt.Sprintf("a-%d", i)); pubErr != nil {
			t.Fatalf("clientA.Publish: %v", pubErr)
		}
	}
	if pubErr := clientB.Publish(t.Context(), "events", "only-b"); pubErr != nil {
		t.Fatalf("clientB.Publish: %v", pubErr)
	}
	for total := uint64(0); total < 3; {
		total += waitNextSignal(t, subA).Messages
	}
	if sig := waitNextSignal(t, subB); sig.Messages != 1 {
		t.Fatalf("clientB signal = %+v, want Messages=1 (prefix isolated)", sig)
	}

	var (
		wg         sync.WaitGroup
		shortSubOK atomic.Int64
		killErr    error
	)
	for id := range 6 {
		wg.Go(func() {
			subCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if s, sErr := clientA.PubSub().SubscribeSignal(subCtx, fmt.Sprintf("churn:%d", id%3)); sErr == nil {
				shortSubOK.Add(1)
				_ = s.Close()
			}
		})
	}
	rawAdmin, err := admin.Raw(t.Context())
	if err != nil {
		t.Fatalf("admin.Raw: %v", err)
	}
	wg.Go(func() {
		killErr = rawAdmin.Do(t.Context(), rawAdmin.B().Arbitrary("CLIENT", "KILL", "TYPE", "pubsub", "USER", userA).Build()).Error()
	})
	wg.Wait()

	if killErr != nil {
		t.Fatalf("CLIENT KILL TYPE pubsub USER %s during churn: %v", userA, killErr)
	}
	if shortSubOK.Load() == 0 {
		t.Fatal("expected at least one short-lived subscriber to succeed during churn")
	}
	for reconnected := false; !reconnected; {
		reconnected = waitNextSignal(t, subA).Reconnected
	}
	if err := clientA.Publish(t.Context(), "events", "post-churn"); err != nil {
		t.Fatalf("Publish post-churn: %v", err)
	}
	if sig := waitNextSignal(t, subA); sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("post-churn live signal = %+v, want {Messages:1 Reconnected:false}", sig)
	}
	if err := clientA.Close(); err != nil {
		t.Fatalf("clientA.Close: %v", err)
	}
	if _, err := clientA.PubSub().SubscribeSignal(t.Context(), "post-close"); !errors.Is(err, redis.ErrPubSubBusClosed) {
		t.Fatalf("post-close SubscribeSignal = %v, want ErrPubSubBusClosed", err)
	}
	waitForNumSub(t, admin, clientA.Key("events"), 0)
}
