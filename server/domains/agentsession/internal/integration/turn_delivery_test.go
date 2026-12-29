package integration_test

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type watchDelivery func(context.Context, string, string, func(op.Event) error) (op.Settlement, error)

func newDeliveryWatch(t *testing.T, turns *store.TurnStore) (store.TurnKey, watchDelivery) {
	t.Helper()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation := uuid.NewV7().String()
	id, err := turncontrol.SessionID(tenant, actor, conversation)
	if err != nil {
		t.Fatal(err)
	}
	reader := sessionoperator.New(nil, nil, turns, nil, nil)
	customer := authctxtest.Customer(actor, tenant, public.PermChatUse)
	return store.TurnKey{TenantID: tenant, SessionID: id}, func(ctx context.Context, message, after string, emit func(op.Event) error) (op.Settlement, error) {
		return reader.WatchTurn(authctx.WithContext(ctx, customer), tenant, actor, conversation, message, after, emit)
	}
}

func requireDeliveryUnavailable(parent context.Context, t *testing.T, watch watchDelivery, message string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	frames := 0
	result, err := watch(ctx, message, "", func(op.Event) error {
		frames++
		return errors.New("unexpected foreign frame")
	})
	if ctx.Err() != nil || frames != 0 || result.CompletedTurnClock != nil {
		t.Fatalf("watch %s: frames=%d result=%+v err=%v context=%v", message, frames, result, err, ctx.Err())
	}
	failure := apperrtest.RequireCode(t, err, public.CodeSessionNotFound)
	if _, settled := failure.Fields["settled_message_id"]; settled {
		t.Fatalf("unavailable stream settled %s", message)
	}
}

func joinDelivery(ctx context.Context, t *testing.T, turns *store.TurnStore, lease store.TurnLease, owner string) string {
	t.Helper()
	joined := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"follow-up"}`}
	if _, err := turns.AdmitControl(ctx, lease.TurnKey, owner, joined); err != nil {
		t.Fatal(err)
	}
	view, err := turns.Inspect(ctx, lease.TurnKey)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != joined.MessageID {
		t.Fatalf("pending follow-up: %+v, %v", view, err)
	}
	if err = turns.Join(ctx, lease, view.Pending[0]); err != nil {
		t.Fatal(err)
	}
	if page, readErr := turns.Read(ctx, lease.TurnKey, joined.MessageID, ""); readErr != nil || page.StreamID != owner || page.Result != nil {
		t.Fatalf("joined stream before settlement: %+v, %v", page, readErr)
	}
	return joined.MessageID
}

// More than one page of decodable data must not hide an alias or bypass a delivery check.
func seedForeignFrames(ctx context.Context, t *testing.T, raw rueidis.Client, stream string) {
	t.Helper()
	for range 129 {
		if err := raw.Do(ctx, raw.B().Xadd().Key(stream).Id("*").FieldValue().FieldValue("payload", `{"request":1,"text":"foreign"}`).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Do(ctx, raw.B().Expire().Key(stream).Seconds(90).Build()).Error(); err != nil {
		t.Fatal(err)
	}
}

func TestWatchTurnRejectsForeignOwnerAndJoinedStream(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key, watch := newDeliveryWatch(t, turns)
	owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"original"}`}
	lease := wdAcquireAndAck(t, turns, key, owner)
	joined := joinDelivery(ctx, t, turns, lease, owner.MessageID)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	receipt := base + ":receipt:" + owner.MessageID
	if n, setErr := raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", uuid.NewV4().String()).Build()).AsInt64(); setErr != nil || n != 0 {
		t.Fatalf("replace delivery: added=%d err=%v", n, setErr)
	}
	seedForeignFrames(ctx, t, raw, base+":stream:"+owner.MessageID)
	for _, id := range []string{owner.MessageID, joined} {
		requireDeliveryUnavailable(ctx, t, watch, id)
	}
	if more, finishErr := turns.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("release mismatched owner: more=%t err=%v", more, finishErr)
	}
	for _, id := range []string{owner.MessageID, joined} {
		requireDeliveryUnavailable(ctx, t, watch, id)
	}
}

func TestWatchTurnWaitsBeforeAckAndReplaysSettledPages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key, watch := newDeliveryWatch(t, turns)
	owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"original"}`}
	if _, err := turns.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := turns.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire: %t, %v", acquired, err)
	}
	if page, readErr := turns.Read(ctx, key, owner.MessageID, ""); readErr != nil || page.StreamID != owner.MessageID || page.Result != nil || len(page.Frames) != 0 {
		t.Fatalf("unacknowledged stream: %+v, %v", page, readErr)
	}
	wait, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	pending, waitErr := watch(wait, owner.MessageID, "", func(op.Event) error { return errors.New("output before ACK") })
	stop()
	if !errors.Is(waitErr, context.DeadlineExceeded) || pending.CompletedTurnClock != nil {
		t.Fatalf("unacknowledged delivery should wait for the caller: %+v, %v", pending, waitErr)
	}
	if _, err = turns.AckAndInspect(ctx, lease, inspectedControl(t, turns, lease, 0, owner.MessageID), -1); err != nil {
		t.Fatal(err)
	}
	joined := joinDelivery(ctx, t, turns, lease, owner.MessageID)
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seedForeignFrames(ctx, t, raw, base+":stream:"+joined)
	const total = 129
	for i := range total {
		if err = turns.Append(ctx, lease, owner.MessageID, `{"request":1,"text":"`+strconv.Itoa(i)+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	first, err := turns.Read(ctx, key, joined, "")
	if err != nil || first.StreamID != owner.MessageID || first.Result != nil || len(first.Frames) != total-1 {
		t.Fatalf("live joined page: frames=%d result=%+v err=%v", len(first.Frames), first.Result, err)
	}
	if more, finishErr := turns.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("settle owner: more=%t err=%v", more, finishErr)
	}
	for _, id := range []string{owner.MessageID, joined} {
		for _, start := range []int{0, len(first.Frames)} {
			after := ""
			if start != 0 {
				after = first.Frames[start-1].Offset
			}
			next := start
			result, watchErr := watch(ctx, id, after, func(event op.Event) error {
				if event.Offset == "" || event.Content != (op.TextDelta{Text: strconv.Itoa(next)}) {
					t.Fatalf("unexpected frame at %d: %+v", next, event)
				}
				next++
				return nil
			})
			if watchErr != nil || next != total || result.CompletedTurnClock == nil || *result.CompletedTurnClock != 1 {
				t.Fatalf("replay %s from %d: next=%d result=%+v err=%v", id, start, next, result, watchErr)
			}
		}
	}
}

func claimAbandonedDelivery(ctx context.Context, t *testing.T, turns *store.TurnStore, lease store.TurnLease) store.RecoveryClaim {
	t.Helper()
	if _, err := turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	claim, err := turns.ClaimDueRecovery(ctx, lease.TurnKey, store.RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil {
		t.Fatalf("claim abandoned delivery: %+v, %v", claim, err)
	}
	return *claim.Claim
}

func backoffAndReacquire(ctx context.Context, t *testing.T, turns *store.TurnStore, lease store.TurnLease, claim store.RecoveryClaim) store.TurnLease {
	t.Helper()
	if res, applyErr := turns.ApplyRecoveryClaim(ctx, claim, store.RecoveryDecision{Action: store.RecoveryActionBackoff}); applyErr != nil || !res.BackedOff {
		t.Fatalf("back off abandoned delivery: %+v, %v", res, applyErr)
	}
	next, acquired, err := turns.Acquire(ctx, lease.TurnKey)
	if err != nil || !acquired || next.Token == lease.Token {
		t.Fatalf("reacquire delivery: acquired=%t err=%v", acquired, err)
	}
	return next
}

func deliveryExpiry(ctx context.Context, t *testing.T, raw rueidis.Client, key string) int64 {
	t.Helper()
	deadline, err := raw.Do(ctx, raw.B().Pexpiretime().Key(key).Build()).AsInt64()
	if err != nil {
		t.Fatal(err)
	}
	return deadline
}

func waitForDeliveryExpiry(ctx context.Context, t *testing.T, raw rueidis.Client, receipt string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for deliveryExpiry(ctx, t, raw, receipt) != -2 {
		if time.Now().After(deadline) {
			t.Fatal("replacement receipt never expired")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A replacement can disappear before any writer has seen it. During this
// interval only reads may run; they must not establish the writer's fence.
func observeForeignDeliveryExpiry(ctx context.Context, t *testing.T, raw rueidis.Client, turns *store.TurnStore, key store.TurnKey, watch watchDelivery, id string, tagged bool) func() {
	t.Helper()
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	receipt, stream := base+":receipt:"+id, base+":stream:"+id
	state, err := raw.Do(ctx, raw.B().Hgetall().Key(base).Build()).AsStrMap()
	foreign := uuid.NewV4().String()
	if err != nil || state["current"] != id || state["current_delivery"] == "" || state["current_delivery"] == foreign || state["current_stream_mismatched"] != "" {
		t.Fatalf("invalid acknowledged delivery: %+v, %v", state, err)
	}
	payload, err := turnview.EncodeFrame(op.Event{RequestIndex: 71, Content: op.TextDelta{Text: "foreign"}})
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{"payload": string(payload)}
	add := raw.B().Xadd().Key(stream).Id("*").FieldValue().FieldValue("payload", string(payload))
	if tagged {
		fields["delivery"] = foreign
		add = add.FieldValue("delivery", foreign)
	}
	offset, err := raw.Do(ctx, add.Build()).ToString()
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Expire().Key(stream).Seconds(90).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", foreign).FieldValue("stream_first", offset).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if n, expiryErr := raw.Do(ctx, raw.B().Pexpire().Key(receipt).Milliseconds(500).Build()).AsInt64(); expiryErr != nil || n != 1 {
		t.Fatalf("set replacement expiry: %d, %v", n, expiryErr)
	}
	receiptExpiry, streamExpiry := deliveryExpiry(ctx, t, raw, receipt), deliveryExpiry(ctx, t, raw, stream)
	if receiptExpiry <= 0 || streamExpiry <= receiptExpiry {
		t.Fatalf("unexpected expiry: receipt=%d stream=%d", receiptExpiry, streamExpiry)
	}
	checkReads := func() {
		t.Helper()
		page, readErr := turns.Read(ctx, key, id, "")
		if len(page.Frames) != 0 || page.Result != nil {
			t.Fatalf("foreign stream exposed: %+v", page)
		}
		_ = apperrtest.RequireCode(t, readErr, public.CodeSessionNotFound)
		requireDeliveryUnavailable(ctx, t, watch, id)
		if tail, tailErr := turns.ReadStreamTail(ctx, key, id); tailErr != nil || tail != (store.StreamTail{}) {
			t.Fatalf("foreign stream supplied a recovery anchor: %+v, %v", tail, tailErr)
		}
		if got, getErr := raw.Do(ctx, raw.B().Hgetall().Key(base).Build()).AsStrMap(); getErr != nil || !maps.Equal(got, state) {
			t.Fatalf("read changed owner state: %+v, %v", got, getErr)
		}
	}
	checkReads()
	if got, getErr := raw.Do(ctx, raw.B().Hget().Key(receipt).Field("delivery").Build()).ToString(); getErr != nil || got != foreign || deliveryExpiry(ctx, t, raw, receipt) != receiptExpiry {
		t.Fatalf("replacement receipt changed before expiry: %q, %v", got, getErr)
	}
	waitForDeliveryExpiry(ctx, t, raw, receipt)
	checkReads()
	return func() {
		t.Helper()
		if deliveryExpiry(ctx, t, raw, receipt) != -2 || deliveryExpiry(ctx, t, raw, stream) != streamExpiry {
			t.Fatal("replacement receipt recreated or foreign stream deadline changed")
		}
		frames, frameErr := raw.Do(ctx, raw.B().Xrange().Key(stream).Start("-").End("+").Build()).AsXRange()
		if frameErr != nil || len(frames) != 1 || frames[0].ID != offset || !maps.Equal(frames[0].FieldValues, fields) {
			t.Fatalf("foreign frame changed: %+v, %v", frames, frameErr)
		}
	}
}

func TestForeignStreamOutlivesUnobservedReceipt(t *testing.T) {
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	raw, err := client.Raw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"missing_delivery", "foreign_delivery"} {
		for _, first := range []string{"Append", "Renew", "ApplyRecoveryClaim", "Finish"} {
			t.Run(format+"/"+first, func(t *testing.T) {
				ctx := t.Context()
				key, watch := newDeliveryWatch(t, turns)
				owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"previous"}`}
				settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
				seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, settings.Protocol, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
				seedSessionCommits(t, pools.Worker, st, key, false, []store.CommitInput{
					{Payload: settings},
					{SourceEventID: owner.MessageID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "previous"}}}},
				}, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
				lease := wdAcquireAndAck(t, turns, key, owner)
				next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
				if wake, admitErr := turns.AdmitControl(ctx, key, owner.MessageID, next); admitErr != nil || !wake {
					t.Fatalf("admit successor: wake=%t err=%v", wake, admitErr)
				}
				queued := inspectedControl(t, turns, lease, 0, next.MessageID)
				base, keyErr := turns.StateKey(key)
				if keyErr != nil {
					t.Fatal(keyErr)
				}
				var claim store.RecoveryClaim
				if first == "ApplyRecoveryClaim" {
					claim = claimAbandonedDelivery(ctx, t, turns, lease)
				}
				unchanged := observeForeignDeliveryExpiry(ctx, t, raw, turns, key, watch, owner.MessageID, format == "foreign_delivery")
				unchanged()
				switch first {
				case "Append":
					if appendErr := turns.Append(ctx, lease, owner.MessageID, "first write"); !errors.Is(appendErr, store.ErrTurnDeliveryMismatch) {
						t.Fatalf("first append after expiry: %v", appendErr)
					}
				case "Renew":
					if renewErr := turns.Renew(ctx, lease, owner.MessageID, next.MessageID); renewErr != nil {
						t.Fatal(renewErr)
					}
				case "ApplyRecoveryClaim":
					lease = backoffAndReacquire(ctx, t, turns, lease, claim)
				}
				if first != "Finish" {
					unchanged()
					if flag, flagErr := raw.Do(ctx, raw.B().Hget().Key(base).Field("current_stream_mismatched").Build()).ToString(); flagErr != nil || flag != "1" {
						t.Fatalf("%s missed foreign frame: flag=%q err=%v", first, flag, flagErr)
					}
					if appendErr := turns.Append(ctx, lease, owner.MessageID, "later write"); !errors.Is(appendErr, store.ErrTurnDeliveryMismatch) {
						t.Fatalf("append after mismatch: %v", appendErr)
					}
					unchanged()
				}
				if more, finishErr := turns.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || !more {
					t.Fatalf("release with successor: more=%t err=%v", more, finishErr)
				}
				unchanged()
				view, inspectErr := turns.Inspect(ctx, key)
				if inspectErr != nil || view.Running || view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].Raw != queued.Raw || !isInRecoveryIndex(ctx, t, client, turns, key) {
					t.Fatalf("successor lost on release: %+v, %v", view, inspectErr)
				}
				if n, flagErr := raw.Do(ctx, raw.B().Hexists().Key(base).Field("current_stream_mismatched").Build()).AsInt64(); flagErr != nil || n != 0 {
					t.Fatalf("mismatch leaked to successor: %d, %v", n, flagErr)
				}
				model := &wdScriptedModel{profile: defaultTestProfile()}
				var handoffs []domain.WakeupRequest
				runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
				events, result := readAllStreamEvents(t, turns, key, next.MessageID)
				if result == nil || result.Code != "" || result.Clock != 2 || len(events) == 0 || events[0].RequestIndex != 1 || model.calls != 1 || len(handoffs) != 0 {
					t.Fatalf("successor did not start a fresh stream: result=%+v events=%+v calls=%d handoffs=%+v", result, events, model.calls, handoffs)
				}
				if !runnerHasDecision(ctx, t, pools.Worker, st, key, next.MessageID) || isInRecoveryIndex(ctx, t, client, turns, key) {
					t.Fatal("successor did not settle its decision and recovery index")
				}
				unchanged()
			})
		}
	}
}

func TestDeliveryMismatchSurvivesReceiptExpiry(t *testing.T) {
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	raw, err := client.Raw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, first := range []string{"Append", "Renew", "ApplyRecoveryClaim"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			key, watch := newDeliveryWatch(t, turns)
			owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"original"}`}
			lease := wdAcquireAndAck(t, turns, key, owner)
			base, keyErr := turns.StateKey(key)
			if keyErr != nil {
				t.Fatal(keyErr)
			}
			assertUnchanged := replaceOwnerReceipt(t, client, base, owner.MessageID)
			assertUnchanged()
			receipt, stream := base+":receipt:"+owner.MessageID, base+":stream:"+owner.MessageID
			streamExpiry := deliveryExpiry(ctx, t, raw, stream)
			foreign, readErr := raw.Do(ctx, raw.B().Hgetall().Key(receipt).Build()).AsStrMap()
			if readErr != nil || foreign["delivery"] == "" || streamExpiry <= 0 {
				t.Fatalf("foreign delivery missing: stream expiry=%d err=%v", streamExpiry, readErr)
			}
			if n, expiryErr := raw.Do(ctx, raw.B().Pexpire().Key(receipt).Milliseconds(500).Build()).AsInt64(); expiryErr != nil || n != 1 {
				t.Fatalf("shorten replacement receipt: %d, %v", n, expiryErr)
			}
			receiptExpiry := deliveryExpiry(ctx, t, raw, receipt)
			if receiptExpiry <= 0 || receiptExpiry >= streamExpiry {
				t.Fatalf("unexpected expiry: receipt=%d stream=%d", receiptExpiry, streamExpiry)
			}
			switch first {
			case "Append":
				if appendErr := turns.Append(ctx, lease, owner.MessageID, "wrong delivery"); !errors.Is(appendErr, store.ErrTurnDeliveryMismatch) {
					t.Fatalf("first append: %v", appendErr)
				}
			case "Renew":
				if renewErr := turns.Renew(ctx, lease, owner.MessageID); renewErr != nil {
					t.Fatal(renewErr)
				}
			case "ApplyRecoveryClaim":
				claim := claimAbandonedDelivery(ctx, t, turns, lease)
				lease = backoffAndReacquire(ctx, t, turns, lease, claim)
			}
			if got, getErr := raw.Do(ctx, raw.B().Hgetall().Key(receipt).Build()).AsStrMap(); getErr != nil || !maps.Equal(got, foreign) || deliveryExpiry(ctx, t, raw, receipt) != receiptExpiry {
				t.Fatalf("%s changed the replacement receipt or its expiry: %v", first, getErr)
			}
			if flag, flagErr := raw.Do(ctx, raw.B().Hget().Key(base).Field("current_stream_mismatched").Build()).ToString(); flagErr != nil || flag != "1" {
				t.Fatalf("%s did not fence the mismatched stream: flag=%q err=%v", first, flag, flagErr)
			}

			// Let Redis expire the replacement. The surviving stream is still foreign.
			waitForDeliveryExpiry(ctx, t, raw, receipt)
			checkForeign := func(step string) {
				t.Helper()
				if deliveryExpiry(ctx, t, raw, receipt) != -2 || deliveryExpiry(ctx, t, raw, stream) != streamExpiry {
					t.Fatalf("%s recreated a receipt or changed the foreign stream expiry", step)
				}
				frames, frameErr := raw.Do(ctx, raw.B().Xrange().Key(stream).Start("-").End("+").Build()).AsXRange()
				if frameErr != nil || len(frames) != 1 || frames[0].FieldValues["payload"] != "foreign" {
					t.Fatalf("%s altered the foreign stream: %+v, %v", step, frames, frameErr)
				}
			}
			checkForeign(first)
			requireDeliveryUnavailable(ctx, t, watch, owner.MessageID)
			if appendErr := turns.Append(ctx, lease, owner.MessageID, "after expiry"); !errors.Is(appendErr, store.ErrTurnDeliveryMismatch) {
				t.Fatalf("append after replacement expiry: %v", appendErr)
			}
			checkForeign("Append")
			if renewErr := turns.Renew(ctx, lease, owner.MessageID); renewErr != nil {
				t.Fatal(renewErr)
			}
			checkForeign("Renew")
			claim := claimAbandonedDelivery(ctx, t, turns, lease)
			lease = backoffAndReacquire(ctx, t, turns, lease, claim)
			checkForeign("ApplyRecoveryClaim")
			if more, finishErr := turns.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || more {
				t.Fatalf("finish after replacement expiry: more=%t err=%v", more, finishErr)
			}
			checkForeign("Finish")
			if n, flagErr := raw.Do(ctx, raw.B().Hexists().Key(base).Field("current_stream_mismatched").Build()).AsInt64(); flagErr != nil || n != 0 {
				t.Fatalf("released turn retained the mismatch marker: %d, %v", n, flagErr)
			}
			if view, inspectErr := turns.Inspect(ctx, key); inspectErr != nil || view.Running || view.Active() || isInRecoveryIndex(ctx, t, client, turns, key) {
				t.Fatalf("mismatched owner not released: %+v, %v", view, inspectErr)
			}
			requireDeliveryUnavailable(ctx, t, watch, owner.MessageID)
		})
	}
}

func TestRunnerReleasesMismatchedOwnerAndWatchdogWakesSuccessor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"previous"}`}
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
	seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, settings.Protocol, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, key, true, []store.CommitInput{
		{Payload: settings},
		{SourceEventID: owner.MessageID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "previous"}}}},
	}, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
	lease := wdAcquireAndAck(t, turns, key, owner)
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	assertUnchanged := replaceOwnerReceipt(t, client, base, owner.MessageID)
	next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
	if wake, admitErr := turns.AdmitControl(ctx, key, owner.MessageID, next); admitErr != nil || !wake {
		t.Fatalf("admit successor: wake=%t, err=%v", wake, admitErr)
	}
	queued := inspectedControl(t, turns, lease, 0, next.MessageID)
	if _, err = turns.SealForClose(ctx, lease, store.CancelCommand{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	claim, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
	if err != nil || claim.Claim == nil {
		t.Fatalf("claim with replaced receipt: %+v, %v", claim, err)
	}
	if res, applyErr := turns.ApplyRecoveryClaim(ctx, *claim.Claim, store.RecoveryDecision{Action: store.RecoveryActionBackoff}); applyErr != nil || !res.BackedOff || res.Attempts != 1 {
		t.Fatalf("recovery backoff: %+v, %v", res, applyErr)
	}
	assertUnchanged()
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, true)
	// The first runner must close the completed turn, not run the successor
	// under the old owner or wait for the foreign receipt to expire.
	var handoffs []domain.WakeupRequest
	model := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, false)
	wantHandoff := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer}
	if model.calls != 0 || len(handoffs) != 1 || handoffs[0] != wantHandoff {
		t.Fatalf("expected one successor handoff, got calls=%d handoffs=%+v", model.calls, handoffs)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || view.Running || view.MessageID != "" || view.Version != queued.Version+1 || len(view.Pending) != 1 || view.Pending[0].Raw != queued.Raw {
		t.Fatalf("successor changed on release: %+v, %v", view, err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := raw.Do(ctx, raw.B().Hgetall().Key(base).Build()).AsStrMap()
	if err != nil || state["clock"] != "1" {
		t.Fatalf("missing settlement fence: %+v, %v", state, err)
	}
	for _, field := range []string{"current", "current_delivery", "current_scope", "current_stream_mismatched", "phase", "closing", "wd_claim", "wd_attempts", "stream_start_commit_index"} {
		if _, present := state[field]; present {
			t.Fatalf("released owner retained %s", field)
		}
	}
	assertUnchanged()
	// Drop the direct wakeup. Only the recovery index can reach the successor.
	due, tracked, err := recoveryScoreMillis(ctx, t, client, turns, key)
	if err != nil || !tracked {
		t.Fatalf("successor lost recovery index: tracked=%t err=%v", tracked, err)
	}
	var wakes []domain.WakeupRequest
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}, watchdog.Config{Now: func() time.Time { return time.UnixMilli(due) }})
	wantWake := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
	if report, sweepErr := wd.Sweep(ctx); sweepErr != nil || report != (watchdog.SweepReport{Scanned: 1, Woken: 1}) || len(wakes) != 1 || wakes[0] != wantWake {
		t.Fatalf("successor sweep: %+v wakes=%+v err=%v", report, wakes, sweepErr)
	}
	handoffs = nil
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, store.TurnKey{TenantID: wakes[0].TenantID, SessionID: wakes[0].SessionID}, &handoffs)
	page, err := turns.Read(ctx, key, next.MessageID, "")
	if err != nil || page.Result == nil || page.Result.Clock != 2 || page.Result.Code != "" || len(page.Frames) == 0 || model.calls != 1 || len(handoffs) != 0 {
		t.Fatalf("successor result=%+v calls=%d handoffs=%+v err=%v", page.Result, model.calls, handoffs, err)
	}
	if !runnerHasDecision(ctx, t, pools.Worker, st, key, next.MessageID) || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatal("successor did not settle its decision and recovery index")
	}
	assertUnchanged()
}

func TestRunnerDoesNotFailDurableReplyOnMismatchedStream(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"continue"}`}
	seedSessionCommits(t, pools.Worker, st, key, true, []store.CommitInput{
		{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}},
		{SourceEventID: owner.MessageID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "continue"}}}},
	})
	lease := wdAcquireAndAck(t, turns, key, owner)
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	assertUnchanged := replaceOwnerReceipt(t, client, base, owner.MessageID)
	if _, err = turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	model := &wdScriptedModel{profile: defaultTestProfile(), turns: []providerStubTurn{{
		events: []llm.StreamEvent{
			llm.TextDeltaEvent{Text: "completed"},
			llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "completed"}},
		},
		res: llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop},
	}}}
	var handoffs []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	if model.calls != 1 || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("expected one completed reply: calls=%d handoffs=%+v", model.calls, handoffs)
	}
	if err = pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		session, readErr := st.GetSession(ctx, r, key.TenantID, key.SessionID)
		if readErr != nil {
			return readErr
		}
		state, readErr := turncontrol.StateAtHead(ctx, st, r, session)
		if session.TurnOpen || state.Stage != domain.StateStageCompletedSuccess {
			t.Errorf("stream mismatch changed the durable outcome: open=%t phase=%s", session.TurnOpen, state.Stage)
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	assertUnchanged()
}

func TestRunnerIsolatesWrongDeliveryBeforeCommit(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	raw, err := client.Raw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		active     bool
		badPayload string
	}{
		{"opening input", false, `{"text":"must not commit"}`},
		{"standalone command", false, `{"command":{"kind":"progress","text":"must not commit"}}`},
		{"follow-up command", true, `{"command":{"kind":"progress","text":"must not commit"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			key, watch := newDeliveryWatch(t, turns)
			settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
			seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, settings.Protocol, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
			owner := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"previous"}`}
			groups := [][]store.CommitInput{{
				{Payload: settings},
				{SourceEventID: owner.MessageID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "previous"}}}},
			}}
			if !tc.active {
				groups = append(groups, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
			}
			seedSessionCommits(t, pools.Worker, st, key, tc.active, groups...)
			lease := wdAcquireAndAck(t, turns, key, owner)
			bad := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: tc.badPayload}
			good := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
			goodSource := "control:" + good.MessageID
			if tc.active {
				// Resume on an already pending input can be a no-op. A new user
				// input must produce its own durable record on this open turn.
				good.Payload = `{"text":"valid follow-up"}`
				goodSource = good.MessageID
			}
			for _, c := range []store.TurnControl{bad, good} {
				if _, admitErr := turns.AdmitControl(ctx, key, owner.MessageID, c); admitErr != nil {
					t.Fatal(admitErr)
				}
			}
			if tc.active {
				if _, releaseErr := turns.Relinquish(ctx, lease, true); releaseErr != nil {
					t.Fatal(releaseErr)
				}
			} else if more, finishErr := turns.Finish(ctx, lease, owner, store.TurnResult{Clock: 1}); finishErr != nil || !more {
				t.Fatalf("finish predecessor: more=%t err=%v", more, finishErr)
			}
			base, keyErr := turns.StateKey(key)
			if keyErr != nil {
				t.Fatal(keyErr)
			}
			readReceipt := func() map[string]string {
				t.Helper()
				fields, readErr := raw.Do(ctx, raw.B().Hgetall().Key(base+":receipt:"+bad.MessageID).Build()).AsStrMap()
				if readErr != nil || fields["delivery"] == "" || fields["expected"] != "1" {
					t.Fatalf("missing original receipt: %v", readErr)
				}
				return fields
			}
			before := readReceipt()
			entry := inspectedControl(t, turns, lease, 0, bad.MessageID)
			if _, _, decodeErr := turncontrol.DecodeTurnControl(entry); decodeErr != nil {
				t.Fatalf("control must be valid before replacing delivery: %v", decodeErr)
			}
			changed := strings.Replace(entry.Raw, before["delivery"], uuid.NewV4().String(), 1)
			if replaceErr := raw.Do(ctx, raw.B().Lset().Key(base+":controls").Index(0).Element(changed).Build()).Error(); replaceErr != nil {
				t.Fatal(replaceErr)
			}
			view, inspectErr := turns.Inspect(ctx, key)
			if inspectErr != nil || len(view.Pending) != 2 || !view.Pending[0].Corrupted || view.Pending[0].Raw != changed ||
				view.Pending[0].Payload != bad.Payload || view.Pending[1].Corrupted || view.Pending[1].MessageID != good.MessageID {
				t.Fatalf("wrong delivery was not isolated: %+v, %v", view, inspectErr)
			}
			requireDeliveryUnavailable(ctx, t, watch, bad.MessageID)
			model := &hookedModelResolver{profile: defaultTestProfile()}
			runRunnerToCompletion(t, pools.Worker, st, model, turns, key)
			if !maps.Equal(before, readReceipt()) {
				t.Fatal("discard changed the original receipt")
			}
			requireDeliveryUnavailable(ctx, t, watch, bad.MessageID)
			if readErr := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
				for _, source := range []string{bad.MessageID, "control:" + bad.MessageID, "progress:" + bad.MessageID, goodSource} {
					_, found, inputErr := st.FindInput(ctx, r, key.TenantID, key.SessionID, source)
					if inputErr != nil {
						return inputErr
					}
					if found != (source == goodSource) {
						t.Errorf("durable source %q found=%t, want only %q", source, found, goodSource)
					}
				}
				return nil
			}); readErr != nil {
				t.Fatal(readErr)
			}
			page, readErr := turns.Read(ctx, key, good.MessageID, "")
			if readErr != nil || page.Result == nil || page.Result.Code != "" || len(page.Frames) == 0 || model.streams != 1 {
				t.Fatalf("surviving command: result=%+v calls=%d err=%v", page.Result, model.streams, readErr)
			}
		})
	}
}
