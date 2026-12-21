package shared_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

func TestIssueBrowserSessionNewDeviceAlertLogic(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	helper := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, shared.CustomerSettings{
		SessionTTL: 24 * time.Hour,
	})
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Locale = "en-US"
	})

	chromeMac126 := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
	chromeMac131 := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	firefoxMac := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:128.0) Gecko/20100101 Firefox/128.0"

	// 1. First-ever signup/login produces zero new_device_login alerts.
	if _, err := helper.IssueBrowserSession(t.Context(), dbtest.FakeTx(), user, nil, public.LoginClient{
		ClientIP: "203.0.113.10", UserAgent: chromeMac126,
	}, shared.AssuranceAAL1); err != nil {
		t.Fatalf("first IssueBrowserSession: %v", err)
	}
	if got := pub.Snapshot(); len(got) != 0 {
		t.Fatalf("first-ever login must not emit new_device_login alert, got %d events", len(got))
	}

	// 2. Returning user with updated Chrome version on same /24 IP produces zero alerts.
	if _, err := helper.IssueBrowserSession(t.Context(), dbtest.FakeTx(), user, nil, public.LoginClient{
		ClientIP: "203.0.113.99", UserAgent: chromeMac131,
	}, shared.AssuranceAAL1); err != nil {
		t.Fatalf("second IssueBrowserSession(same device+subnet): %v", err)
	}
	if got := pub.Snapshot(); len(got) != 0 {
		t.Fatalf("same device fingerprint and /24 IP must not emit alert, got %d events", len(got))
	}

	// 3. Returning user with different browser on same IP emits SecurityAlertNewDeviceLogin.
	if _, err := helper.IssueBrowserSession(t.Context(), dbtest.FakeTx(), user, nil, public.LoginClient{
		ClientIP: "203.0.113.10", UserAgent: firefoxMac,
	}, shared.AssuranceAAL1); err != nil {
		t.Fatalf("third IssueBrowserSession(new browser): %v", err)
	}
	published := pub.Snapshot()
	if len(published) != 1 {
		t.Fatalf("expected 1 new_device_login event, got %d", len(published))
	}
	alert1, ok := published[0].Data.(public.SecurityAlertV1)
	if !ok || alert1.AlertKind != public.SecurityAlertNewDeviceLogin || alert1.DeviceSummary != "Firefox on macOS" || alert1.IPMasked != "203.0.113.0/24" {
		t.Fatalf("unexpected first alert: ok=%v payload=%+v", ok, alert1)
	}

	// 4. Returning user with known browser on a new IP /24 emits SecurityAlertNewDeviceLogin.
	if _, err := helper.IssueBrowserSession(t.Context(), dbtest.FakeTx(), user, nil, public.LoginClient{
		ClientIP: "198.51.100.42", UserAgent: chromeMac131,
	}, shared.AssuranceAAL1); err != nil {
		t.Fatalf("fourth IssueBrowserSession(new subnet): %v", err)
	}
	published = pub.Snapshot()
	if len(published) != 2 {
		t.Fatalf("expected 2 new_device_login events, got %d", len(published))
	}
	alert2, ok := published[1].Data.(public.SecurityAlertV1)
	if !ok || alert2.AlertKind != public.SecurityAlertNewDeviceLogin || alert2.DeviceSummary != "Chrome on macOS" || alert2.IPMasked != "198.51.100.0/24" {
		t.Fatalf("unexpected second alert: ok=%v payload=%+v", ok, alert2)
	}
}
