package redistest_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestExternalRedisAddrSafetyGuards(t *testing.T) {
	cases := []struct {
		name        string
		addr        string
		allowRemote string
		devPort     string
		wantErr     string
	}{
		{
			name:    "rejects_empty_addr",
			addr:    "",
			wantErr: redistest.RedisAddrEnv,
		},
		{
			name:    "rejects_malformed_addr",
			addr:    "not-a-host-port",
			wantErr: "invalid",
		},
		{
			name:    "rejects_invalid_url_scheme",
			addr:    "http://127.0.0.1:26379",
			wantErr: "scheme",
		},
		{
			name:    "rejects_remote_host_by_default",
			addr:    "redis.example.com:6379",
			wantErr: "non-loopback",
		},
		{
			name:    "rejects_default_dev_port_16379",
			addr:    "127.0.0.1:16379",
			wantErr: "16379",
		},
		{
			name:    "rejects_worktree_dev_redis_port",
			addr:    "redis://127.0.0.1:17379/0",
			devPort: "17379",
			wantErr: "DEV_REDIS_PORT",
		},
		{
			name:    "rejects_invalid_db_index",
			addr:    "redis://127.0.0.1:26379/notanint",
			wantErr: "DB index",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(redistest.RedisAddrEnv, tc.addr)
			t.Setenv("MEMOH_TEST_ALLOW_REMOTE_REDIS", tc.allowRemote)
			t.Setenv("DEV_REDIS_PORT", tc.devPort)

			_, err := redistest.OpenRedis(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("OpenRedis err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestFakeRateLimiterDecisionsErrorsAndConcurrency(t *testing.T) {
	t.Parallel()

	var _ redis.RateLimiter = (*redistest.FakeRateLimiter)(nil)

	rl := redistest.NewFakeRateLimiter(true)
	res, err := rl.Allow(t.Context(), "login:ip:1.2.3.4", 10, time.Minute)
	if err != nil || !res.Allowed || res.Remaining != 10 || res.RetryAfter != 0 {
		t.Fatalf("Allow(allowed=true) = (%+v, %v), want allowed=true remaining=10 retryAfter=0", res, err)
	}
	if rl.Calls() != 1 || rl.LastKey() != "login:ip:1.2.3.4" {
		t.Fatalf("Calls=%d LastKey=%q, want 1 and login:ip:1.2.3.4", rl.Calls(), rl.LastKey())
	}

	rl.RetryAfter = 35 * time.Second
	rl.SetAllow(false)
	res, err = rl.Allow(t.Context(), "invite:tenant:1", 5, time.Minute)
	if err != nil || res.Allowed || res.Remaining != 0 || res.RetryAfter != 35*time.Second {
		t.Fatalf("Allow(allowed=false) = (%+v, %v), want denied with RetryAfter=35s", res, err)
	}
	if rl.Calls() != 2 || rl.LastKey() != "invite:tenant:1" {
		t.Fatalf("Calls=%d LastKey=%q, want 2 and invite:tenant:1", rl.Calls(), rl.LastKey())
	}

	injected := errors.New("redis down")
	rl.SetErr(injected)
	if _, err := rl.Allow(t.Context(), "err:key", 5, time.Minute); !errors.Is(err, injected) {
		t.Fatalf("Allow(err) err = %v, want %v", err, injected)
	}
	if rl.Calls() != 3 || rl.LastKey() != "err:key" {
		t.Fatalf("Calls=%d LastKey=%q, want 3 and err:key", rl.Calls(), rl.LastKey())
	}

	rl.SetErr(nil)
	rl.Reset()
	if rl.Calls() != 0 || rl.LastKey() != "" {
		t.Fatalf("Reset did not clear state: calls=%d lastKey=%q", rl.Calls(), rl.LastKey())
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			rl.SetAllow(true)
			_, _ = rl.Allow(t.Context(), "concurrent:key", 4, time.Second)
			_ = rl.Calls()
			_ = rl.LastKey()
		})
	}
	wg.Wait()
	if rl.Calls() != 8 || rl.LastKey() != "concurrent:key" {
		t.Fatalf("concurrent calls=%d lastKey=%q, want 8 and concurrent:key", rl.Calls(), rl.LastKey())
	}
}

func TestOpenRedisProvidesIsolatedPrefixesOnSharedServer(t *testing.T) {
	t.Parallel()
	tr := redistest.Connect(t)

	clientA := tr.NewClient(t)
	clientB := tr.NewClient(t)

	rawA, err := clientA.Raw(t.Context())
	if err != nil {
		t.Fatalf("clientA Raw: %v", err)
	}
	rawB, err := clientB.Raw(t.Context())
	if err != nil {
		t.Fatalf("clientB Raw: %v", err)
	}
	if setErr := rawA.Do(t.Context(), rawA.B().Set().Key(clientA.Key("shared_key")).Value("value_a").Ex(time.Minute).Build()).Error(); setErr != nil {
		t.Fatalf("clientA Set: %v", setErr)
	}
	valA, err := rawA.Do(t.Context(), rawA.B().Get().Key(clientA.Key("shared_key")).Build()).ToString()
	if err != nil || valA != "value_a" {
		t.Fatalf("clientA Get = (%q, %v), want (value_a, nil)", valA, err)
	}
	_, errB := rawB.Do(t.Context(), rawB.B().Get().Key(clientB.Key("shared_key")).Build()).ToString()
	if !rueidis.IsRedisNil(errB) {
		t.Fatalf("clientB Get err = %v, want rueidis.Nil (full KeyPrefix isolation)", errB)
	}

	// Verify atomic IncrWithTTL Lua script on live Redis 8: initial TTL, non-extending repeat, and healing TTL-less key.
	eph := redis.NewEphemeralStore(clientA)
	n1, err := eph.IncrWithTTL(t.Context(), "tries:live", 5*time.Minute)
	if err != nil || n1 != 1 {
		t.Fatalf("IncrWithTTL #1 = (%d, %v), want (1, nil)", n1, err)
	}
	pttl1, err := rawA.Do(t.Context(), rawA.B().Pttl().Key(clientA.Key("tries:live")).Build()).AsInt64()
	if err != nil || pttl1 <= 0 || pttl1 > int64((5*time.Minute)/time.Millisecond) {
		t.Fatalf("PTTL after #1 = (%d, %v), want (0, 300000]", pttl1, err)
	}
	n2, err := eph.IncrWithTTL(t.Context(), "tries:live", 10*time.Minute)
	if err != nil || n2 != 2 {
		t.Fatalf("IncrWithTTL #2 = (%d, %v), want (2, nil)", n2, err)
	}
	pttl2, err := rawA.Do(t.Context(), rawA.B().Pttl().Key(clientA.Key("tries:live")).Build()).AsInt64()
	if err != nil || pttl2 <= 0 || pttl2 > int64((5*time.Minute)/time.Millisecond) {
		t.Fatalf("PTTL after #2 = (%d, %v), want original TTL preserved <= 300000", pttl2, err)
	}
	if setErr := rawA.Do(t.Context(), rawA.B().Set().Key(clientA.Key("tries:nottl")).Value("4").Build()).Error(); setErr != nil {
		t.Fatalf("raw SET without TTL: %v", setErr)
	}
	n3, err := eph.IncrWithTTL(t.Context(), "tries:nottl", 2*time.Minute)
	if err != nil || n3 != 5 {
		t.Fatalf("IncrWithTTL(nottl) = (%d, %v), want (5, nil)", n3, err)
	}
	pttl3, err := rawA.Do(t.Context(), rawA.B().Pttl().Key(clientA.Key("tries:nottl")).Build()).AsInt64()
	if err != nil || pttl3 <= 0 || pttl3 > int64((2*time.Minute)/time.Millisecond) {
		t.Fatalf("PTTL after healing TTL-less key = (%d, %v), want (0, 120000]", pttl3, err)
	}
}

func TestRedis8Live_ScriptsAndMinimalACL(t *testing.T) {
	t.Parallel()
	tr := redistest.Connect(t)

	admin := tr.NewClient(t)
	adminRaw, err := admin.Raw(t.Context())
	if err != nil {
		t.Fatalf("admin Raw: %v", err)
	}

	// Configure a per-test unique minimal ACL user restricted strictly to one key/channel prefix.
	prefixCfg := tr.NewConfig()
	prefix := prefixCfg.KeyPrefix
	aclUser := "minacl_" + randomACLHex(t, 8)
	aclPass := "minacl-" + randomACLHex(t, 12)
	aclCmd := adminRaw.B().AclSetuser().Username(aclUser).Rule(
		"on",
		">"+aclPass,
		"~"+prefix+"*",
		"&"+prefix+"*",
		"-@all",
		"+hello",
		"+ping",
		"+subscribe",
		"+unsubscribe",
		"+publish",
		"+set",
		"+get",
		"+getdel",
		"+del",
		"+incr",
		"+pexpire",
		"+evalsha",
		"+eval",
		"+time",
	).Build()
	if aclErr := adminRaw.Do(t.Context(), aclCmd).Error(); aclErr != nil {
		t.Fatalf("ACL SETUSER: %v", aclErr)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = adminRaw.Do(cleanCtx, adminRaw.B().AclDeluser().Username(aclUser).Build()).Error()
	})

	prefixCfg.Username = aclUser
	prefixCfg.Password = config.NewSecret(aclPass)
	client, err := redis.Open(prefixCfg)
	if err != nil {
		t.Fatalf("redis.Open(%s): %v", aclUser, err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx := t.Context()
	if pingErr := client.Ping(ctx); pingErr != nil {
		t.Fatalf("minacl Ping: %v", pingErr)
	}

	// 1. EphemeralStore DeleteIfEqual + CRUD round-trip under minimal ACL.
	eph := redis.NewEphemeralStore(client)
	if ok, dErr := eph.DeleteIfEqual(ctx, "cas:missing", []byte("a")); dErr != nil || ok {
		t.Fatalf("DeleteIfEqual(missing) = (%v, %v), want (false, nil)", ok, dErr)
	}
	if setErr := eph.Set(ctx, "cas:k", []byte("tok-1"), time.Minute); setErr != nil {
		t.Fatalf("Set: %v", setErr)
	}
	if ok, nxErr := eph.SetNX(ctx, "cas:k", []byte("tok-2"), time.Minute); nxErr != nil || ok {
		t.Fatalf("SetNX existing = (%v, %v), want (false, nil)", ok, nxErr)
	}
	if ok, dErr := eph.DeleteIfEqual(ctx, "cas:k", []byte("wrong")); dErr != nil || ok {
		t.Fatalf("DeleteIfEqual(wrong) = (%v, %v), want (false, nil)", ok, dErr)
	}
	if ok, dErr := eph.DeleteIfEqual(ctx, "cas:k", []byte("tok-1")); dErr != nil || !ok {
		t.Fatalf("DeleteIfEqual(match) = (%v, %v), want (true, nil)", ok, dErr)
	}
	if _, ok, gErr := eph.Get(ctx, "cas:k"); gErr != nil || ok {
		t.Fatalf("Get after DeleteIfEqual = (%v, %v), want (false, nil)", ok, gErr)
	}
	if n, iErr := eph.IncrWithTTL(ctx, "cnt:1", time.Minute); iErr != nil || n != 1 {
		t.Fatalf("IncrWithTTL = (%d, %v), want (1, nil)", n, iErr)
	}
	if setErr := eph.Set(ctx, "once:1", []byte("v1"), time.Minute); setErr != nil {
		t.Fatalf("Set once:1: %v", setErr)
	}
	if got, ok, gdErr := eph.GetDel(ctx, "once:1"); gdErr != nil || !ok || string(got) != "v1" {
		t.Fatalf("GetDel once:1 = (%q, %v, %v), want (v1, true, nil)", got, ok, gdErr)
	}
	if delErr := eph.Delete(ctx, "cnt:1"); delErr != nil {
		t.Fatalf("Delete cnt:1: %v", delErr)
	}

	// 2. GCRA RateLimiter Lua script (server TIME) stays inside key_prefix and minimal ACL.
	rl := redis.NewRateLimiter(client)
	r1, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.10", 2, 2*time.Second)
	if err != nil || !r1.Allowed || r1.Remaining != 1 {
		t.Fatalf("Allow #1 = (%+v, %v), want allowed remaining=1", r1, err)
	}
	r2, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.10", 2, 2*time.Second)
	if err != nil || !r2.Allowed || r2.Remaining != 0 {
		t.Fatalf("Allow #2 = (%+v, %v), want allowed remaining=0", r2, err)
	}
	r3, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.10", 2, 2*time.Second)
	if err != nil || r3.Allowed || r3.RetryAfter <= 0 || r3.RetryAfter > 2*time.Second {
		t.Fatalf("Allow #3 = (%+v, %v), want denied with 0 < RetryAfter <= 2s", r3, err)
	}
	exists, err := adminRaw.Do(ctx, adminRaw.B().Exists().Key(client.Key("rate:auth:otp:ip:203.0.113.10")).Build()).AsInt64()
	if err != nil || exists != 1 {
		t.Fatalf("expected rate-limit key under client.Key prefix, exists=%d err=%v", exists, err)
	}

	// 3. Pub/Sub round-trip succeeds under minimal ACL.
	sub, err := client.PubSub().SubscribeSignal(ctx, "acl:invalidate")
	if err != nil {
		t.Fatalf("minacl SubscribeSignal: %v", err)
	}
	defer func() { _ = sub.Close() }()
	if pubErr := client.Publish(ctx, "acl:invalidate", "ok"); pubErr != nil {
		t.Fatalf("minacl Publish: %v", pubErr)
	}
	nextCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if sig, nErr := sub.Next(nextCtx); nErr != nil || sig.Messages != 1 {
		t.Fatalf("minacl sub.Next = (%+v, %v), want Messages=1", sig, nErr)
	}

	// 4. Cross-prefix key and channel access must be rejected with NOPERM.
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatalf("minacl Raw: %v", err)
	}
	if err := raw.Do(ctx, raw.B().Get().Key("other:forbidden").Build()).Error(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("cross-prefix GET err = %v, want NOPERM", err)
	}
	if err := raw.Do(ctx, raw.B().Publish().Channel("other:forbidden").Message("x").Build()).Error(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("cross-prefix PUBLISH err = %v, want NOPERM", err)
	}
}

func randomACLHex(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("crypto/rand.Read: %v", err)
	}
	return hex.EncodeToString(buf)
}
