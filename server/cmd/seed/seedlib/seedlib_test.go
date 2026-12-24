package seedlib

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"
	"go.yaml.in/yaml/v3"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestDeterministicCredentialsAndHelpers(t *testing.T) {
	t.Parallel()

	id1 := DeterministicUUIDv7(0x000, 1)
	id2 := DeterministicUUIDv7(0x000, 1)
	if id1 != id2 || id1.String() != "01900000-0000-7000-8000-000000000001" {
		t.Fatalf("unexpected deterministic UUIDv7: %s / %s", id1, id2)
	}
	reqID := DeterministicRequestID(0x401, 1)
	if parsed, err := telemetry.ParseRequestID(reqID); err != nil || parsed.String() != reqID {
		t.Fatalf("DeterministicRequestID = %q, want canonical req_ TypeID (%v)", reqID, err)
	}
	traceID := DeterministicTraceID(0x402, 1)
	if len(traceID) != 32 {
		t.Fatalf("DeterministicTraceID len = %d, want 32 (%q)", len(traceID), traceID)
	}
	if parsedTrace, err := trace.TraceIDFromHex(traceID); err != nil || !parsedTrace.IsValid() {
		t.Fatalf("DeterministicTraceID = %q, want valid non-zero W3C trace id (%v)", traceID, err)
	}

	sess := DeriveDevSessionSecret("customer-founder")
	if !iampub.IsSessionTokenShape(sess.Plaintext) || sess != DeriveDevSessionSecret("customer-founder") {
		t.Fatalf("unexpected deterministic session secret: %+v", sess)
	}

	pat := DeriveDevStructuredSecret("mc_pat_live", "founder-primary")
	if !strings.HasPrefix(pat.Plaintext, "mc_pat_live_") || !strings.HasPrefix(pat.DisplayPrefix, "mc_pat_live_") {
		t.Fatalf("unexpected structured secret: %+v", pat)
	}
	if pat != DeriveDevStructuredSecret("mc_pat_live", "founder-primary") {
		t.Fatal("structured secret derivation is not deterministic")
	}

	if got := ResolveCredentialEnv("  "); got != iampub.EnvLive {
		t.Fatalf("ResolveCredentialEnv(blank) = %q, want %q", got, iampub.EnvLive)
	}
	if got := ResolveCredentialEnv(" test "); got != "test" {
		t.Fatalf("ResolveCredentialEnv(test) = %q, want test", got)
	}
}

func TestGeneratorDeterminismAndNaming(t *testing.T) {
	t.Parallel()

	g1 := NewGenerator("")
	g2 := NewGenerator(DefaultSeed)
	gCustom := NewGenerator("custom-seed-42")

	if !g1.IsDefaultSeed() || g1.Seed() != DefaultSeed || gCustom.IsDefaultSeed() {
		t.Fatalf("unexpected generator seed state: g1=%q gCustom=%q", g1.Seed(), gCustom.Seed())
	}

	seen := make(map[uuid.UUID]struct{}, 500)
	for i := range 500 {
		key := string(rune('a'+(i%26))) + "-" + strings.Repeat("x", i%5) + "-" + string(rune('0'+(i%10)))
		id := g1.UUID("scope-a", key)
		if id[6]>>4 != 7 || id[8]>>6 != 2 {
			t.Fatalf("UUID version/variant mismatch: ver=%d var=%d (%s)", id[6]>>4, id[8]>>6, id)
		}
		if id != g2.UUID("scope-a", key) {
			t.Fatalf("UUID not deterministic for key %q", key)
		}
		if id == gCustom.UUID("scope-a", key) {
			t.Fatalf("different seeds produced colliding UUID %s", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) < 100 {
		t.Fatalf("unexpected UUID collisions: %d unique", len(seen))
	}

	if g1.Bytes32("k", "v") != g2.Bytes32("k", "v") || g1.Bytes32("k", "v") == gCustom.Bytes32("k", "v") {
		t.Fatal("Bytes32 determinism/isolation mismatch")
	}

	r1 := g1.RNG("stream-1")
	r2 := g2.RNG("stream-1")
	rOther := g1.RNG("stream-2")
	for range 10 {
		v1, v2 := r1.Uint64(), r2.Uint64()
		if v1 != v2 {
			t.Fatalf("RNG stream not deterministic: %d != %d", v1, v2)
		}
		if v1 == rOther.Uint64() {
			t.Fatalf("distinct RNG streams collided unexpectedly: %d", v1)
		}
	}

	if g1.SessionSecret("customer-founder") != DeriveDevSessionSecret("customer-founder") {
		t.Fatal("default seed SessionSecret must preserve anchor compatibility")
	}
	if gCustom.SessionSecret("customer-founder") == DeriveDevSessionSecret("customer-founder") {
		t.Fatal("custom seed SessionSecret should differ from default seed")
	}
	if g1.StructuredSecret("mc_pat_live", "founder-primary") != DeriveDevStructuredSecret("mc_pat_live", "founder-primary") {
		t.Fatal("default seed StructuredSecret must preserve anchor compatibility")
	}
	if gCustom.StructuredSecret("mc_pat_live", "founder-primary") == DeriveDevStructuredSecret("mc_pat_live", "founder-primary") {
		t.Fatal("custom seed StructuredSecret should differ from default seed")
	}

	if got := g1.NamedEmail("founder", DefaultDevEmailDomain, 1); got != "founder@dev.memoh.ai" {
		t.Fatalf("NamedEmail(1) = %q", got)
	}
	if got := g1.NamedEmail("founder", DefaultDevEmailDomain, 2); got != "founder-2@dev.memoh.ai" {
		t.Fatalf("NamedEmail(2) = %q", got)
	}
	if got := g1.NamedDisplay("Founder Dev", 1); got != "Founder Dev" {
		t.Fatalf("NamedDisplay(1) = %q", got)
	}
	if got := g1.NamedDisplay("Founder Dev", 3); got != "Founder Dev 3" {
		t.Fatalf("NamedDisplay(3) = %q", got)
	}
}

func TestCoreSpecResolutionPrecedenceAndValidation(t *testing.T) {
	t.Parallel()

	minSpec := DefaultCoreSpec(ProfileMinimal)
	if minSpec.Actors.Owners != 2 || minSpec.Actors.Admins != 0 || minSpec.Actors.Members != 0 ||
		!minSpec.Actors.IncludeJITCustomer || minSpec.Volumes.InboxItems != 0 {
		t.Fatalf("unexpected minimal preset: %+v", minSpec)
	}
	richSpec := DefaultCoreSpec(ProfileRich)
	if richSpec.Actors.Owners != 2 || richSpec.Actors.Admins != 2 || richSpec.Actors.Members != 2 ||
		richSpec.Actors.ExtraUsers != RichExtraUserCount || richSpec.Actors.ExtraTenants != RichExtraTenantCount ||
		richSpec.Volumes.SecurityEvents != SecurityEventSeedCount || richSpec.Volumes.InboxItems != DefaultRichInboxItems {
		t.Fatalf("unexpected rich preset: %+v", richSpec)
	}
	scaleSpec := DefaultCoreSpec(ProfileScale)
	if scaleSpec.Actors.Owners != 3 || scaleSpec.Actors.Admins != 3 || scaleSpec.Actors.Members != 5 ||
		scaleSpec.Actors.ExtraUsers != 120 || scaleSpec.Actors.ExtraTenants != 45 ||
		scaleSpec.Volumes.SecurityEvents != 120 || scaleSpec.Volumes.InboxItems != 120 {
		t.Fatalf("unexpected scale preset: %+v", scaleSpec)
	}

	yamlSpec := []byte(`
profile: rich
seed: yaml-seed
at: "2026-12-05T08:30:00Z"
scale: 2
actors:
  owners: 4
  admins: 1
  extra_users: 10
  include_jit_customer: false
volumes:
  security_events: 15
  inbox_items: 12
host_extension_block:
  ignored_by_core: true
`)
	resolved, err := ResolveCoreSpec(
		ProfileMinimal,
		yamlSpec,
		WithAdmins(3),
		WithExtraTenants(7),
	)
	if err != nil {
		t.Fatalf("ResolveCoreSpec: %v", err)
	}
	if resolved.Profile != ProfileRich || resolved.Seed != "yaml-seed" || resolved.Scale != 2 {
		t.Fatalf("unexpected resolved header: %+v", resolved)
	}
	if resolved.Actors.Owners != 4 || resolved.Actors.Admins != 3 || resolved.Actors.Members != 2 ||
		resolved.Actors.IncludeJITCustomer {
		t.Fatalf("unexpected resolved actors: %+v", resolved.Actors)
	}
	// Bulk volumes are multiplied by scale=2.
	if resolved.Actors.ExtraUsers != 20 || resolved.Actors.ExtraTenants != 14 ||
		resolved.Volumes.SecurityEvents != 30 || resolved.Volumes.InboxItems != 24 {
		t.Fatalf("unexpected scaled bulk volumes: %+v", resolved)
	}
	ref, err := resolved.ReferenceTime(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || ref != time.Date(2026, 12, 5, 8, 30, 0, 0, time.UTC) {
		t.Fatalf("ReferenceTime = (%v, %v)", ref, err)
	}

	// Explicit WithProfile overrides YAML profile.
	overridden, err := ResolveCoreSpec(ProfileMinimal, yamlSpec, WithProfile(ProfileScale), WithScale(1))
	if err != nil {
		t.Fatalf("ResolveCoreSpec(override profile): %v", err)
	}
	if overridden.Profile != ProfileScale || overridden.Actors.Members != 5 {
		t.Fatalf("expected WithProfile(scale) to select scale preset, got %+v", overridden)
	}

	// Validation error cases.
	for _, tc := range []struct {
		name string
		ov   CoreSpecOverride
	}{
		{"zero_owners", WithOwners(0)},
		{"too_many_owners", WithOwners(MaxSpecCount + 1)},
		{"negative_admins", WithAdmins(-1)},
		{"zero_scale", WithScale(0)},
		{"bad_at", WithAt("not-a-timestamp")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, valErr := ResolveCoreSpec(ProfileRich, nil, tc.ov); !errors.Is(valErr, ErrInvalidSpec) {
				t.Fatalf("ResolveCoreSpec(%s) = %v, want ErrInvalidSpec", tc.name, valErr)
			}
		})
	}
}

func TestDexLocalSubjectAndRenderOIDC(t *testing.T) {
	t.Parallel()

	// Verified empirically against live ghcr.io/dexidp/dex:v2.46.0-alpine ID token sub claims.
	vectors := []struct {
		userID string
		want   string
	}{
		{"01900000-0000-7000-8000-000000000002", "CiQwMTkwMDAwMC0wMDAwLTcwMDAtODAwMC0wMDAwMDAwMDAwMDISBWxvY2Fs"},
		{">>>???", "CgY-Pj4_Pz8SBWxvY2Fs"},
		{"a", "CgFhEgVsb2NhbA"},
	}
	for _, v := range vectors {
		if got := DexLocalSubject(v.userID); got != v.want {
			t.Fatalf("DexLocalSubject(%q) = %q, want %q", v.userID, got, v.want)
		}
	}

	spec := DefaultCoreSpec(ProfileRich)
	customers := PlanNamedCustomers(spec)
	if len(customers) != 6 {
		t.Fatalf("PlanNamedCustomers(rich) len = %d, want 6", len(customers))
	}
	users := BuildCustomerDexUsers(customers, true, SuspendedCustomerDexUser(spec.Seed))
	if len(users) != 8 || users[len(users)-2].Email != SuspendedEmail || users[len(users)-1].Email != JITCustomerEmail {
		t.Fatalf("unexpected BuildCustomerDexUsers: len=%d tail=%+v", len(users), users[len(users)-2:])
	}

	raw, err := RenderDexConfig(DexConfigSpec{
		StaticUsers:   users,
		StaticClients: []DexStaticClient{DefaultCustomerDexClient()},
	})
	if err != nil {
		t.Fatalf("RenderDexConfig: %v", err)
	}
	var parsed dexYAMLDocument
	if unmarshalErr := yaml.Unmarshal(raw, &parsed); unmarshalErr != nil {
		t.Fatalf("unmarshal rendered dex yaml: %v", unmarshalErr)
	}
	if parsed.Issuer != DefaultOIDCIssuerTemplate || !parsed.EnablePasswordDB || len(parsed.StaticPasswords) != 8 || len(parsed.StaticClients) != 1 {
		t.Fatalf("unexpected parsed dex yaml: %+v", parsed)
	}

	// Duplicate email must be rejected.
	dupUsers := append(BuildCustomerDexUsers(customers[:1], false), BuildCustomerDexUsers(customers[:1], false)...)
	if _, dupErr := RenderDexConfig(DexConfigSpec{StaticUsers: dupUsers, StaticClients: []DexStaticClient{DefaultCustomerDexClient()}}); dupErr == nil {
		t.Fatal("expected RenderDexConfig to reject duplicate emails")
	}

	// Atomic write reports changed=true on create, false on identical write, true on update.
	outPath := filepath.Join(t.TempDir(), "sub", "config.local.yaml")
	changed, err := WriteFileAtomicIfChanged(outPath, raw)
	if err != nil || !changed {
		t.Fatalf("first WriteFileAtomicIfChanged = (%v, %v), want (true, nil)", changed, err)
	}
	changed, err = WriteFileAtomicIfChanged(outPath, raw)
	if err != nil || changed {
		t.Fatalf("second WriteFileAtomicIfChanged = (%v, %v), want (false, nil)", changed, err)
	}
	changed, err = WriteFileAtomicIfChanged(outPath, append(raw, '\n'))
	if err != nil || !changed {
		t.Fatalf("third WriteFileAtomicIfChanged = (%v, %v), want (true, nil)", changed, err)
	}
}

func TestProfileAndFormattingHelpers(t *testing.T) {
	t.Parallel()

	if p, err := ParseProfile(" minimal "); err != nil || p != ProfileMinimal {
		t.Fatalf("ParseProfile(minimal) = (%q, %v)", p, err)
	}
	if p, err := ParseProfile("RICH"); err != nil || p != ProfileRich {
		t.Fatalf("ParseProfile(RICH) = (%q, %v)", p, err)
	}
	if p, err := ParseProfile("scale"); err != nil || p != ProfileScale {
		t.Fatalf("ParseProfile(scale) = (%q, %v)", p, err)
	}
	if _, err := ParseProfile("unknown"); !errors.Is(err, ErrInvalidProfile) {
		t.Fatalf("ParseProfile(unknown) = %v, want %v", err, ErrInvalidProfile)
	}

	if got := FirstNonEmpty("", "  ", "postgres://a", "postgres://b"); got != "postgres://a" {
		t.Fatalf("FirstNonEmpty = %q", got)
	}
	if got := FormatListenURL(":18080", "fallback"); got != "http://127.0.0.1:18080" {
		t.Fatalf("FormatListenURL(:18080) = %q", got)
	}
	if got := FormatListenURL("https://example.com", "fallback"); got != "https://example.com" {
		t.Fatalf("FormatListenURL(https) = %q", got)
	}

	if got := FormatRoleEmailSummary("OWNER", []string{"a@x", "b@x"}); !strings.Contains(got, "OWNER (x2):") || !strings.Contains(got, "a@x, b@x") {
		t.Fatalf("FormatRoleEmailSummary(2) = %q", got)
	}
	if got := FormatRoleEmailSummary("MEMBER", []string{"1", "2", "3", "4", "5", "6", "7", "8"}); !strings.Contains(got, "(+2 more)") {
		t.Fatalf("FormatRoleEmailSummary(8) = %q", got)
	}

	var buf bytes.Buffer
	if err := WriteJSONReport(&buf, map[string]int{"users": 1}); err != nil {
		t.Fatalf("WriteJSONReport: %v", err)
	}
	if !strings.Contains(buf.String(), `"users": 1`) {
		t.Fatalf("unexpected JSON report: %s", buf.String())
	}

	buf.Reset()
	err := WriteCheatSheet(&buf, CheatSheetSpec{
		Title:  "=== Title ===",
		Footer: "=============",
		Sections: []CheatSheetSection{
			{Lines: []string{"Line 1"}},
			{Header: "--- Empty ---", Lines: nil},
			{Header: "--- Sec ---", Lines: []string{"Line 2"}},
		},
	})
	if err != nil {
		t.Fatalf("WriteCheatSheet: %v", err)
	}
	want := "\n=== Title ===\nLine 1\n\n--- Sec ---\nLine 2\n=============\n"
	if buf.String() != want {
		t.Fatalf("WriteCheatSheet mismatch:\ngot:\n%q\nwant:\n%q", buf.String(), want)
	}
}

func TestSpreadTimestampsMonotonicAndBounded(t *testing.T) {
	t.Parallel()

	anchor := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for _, windowDays := range []int{0, 1, 3, 7, 8, 9, 14, 30, 90} {
		effectiveDays := windowDays
		if effectiveDays <= 0 {
			effectiveDays = 7
		}
		earliest := anchor.Add(-time.Duration(effectiveDays) * 24 * time.Hour)
		for _, total := range []int{1, 4, 9, 20, 48} {
			got := SpreadTimestamps(anchor, total, 8, windowDays)
			if len(got) != total {
				t.Fatalf("window=%d total=%d: len=%d", windowDays, total, len(got))
			}
			for i, ts := range got {
				if !ts.Before(anchor) {
					t.Errorf("window=%d total=%d [%d]=%v not before anchor %v", windowDays, total, i, ts, anchor)
				}
				if ts.Before(earliest) {
					t.Errorf("window=%d total=%d [%d]=%v precedes window start %v", windowDays, total, i, ts, earliest)
				}
				if i > 0 && ts.Before(got[i-1]) {
					t.Errorf("window=%d total=%d [%d]=%v precedes [%d]=%v", windowDays, total, i, ts, i-1, got[i-1])
				}
			}
		}
	}
}

func TestBuildInboxTemplatesSkipCustomerOIDC(t *testing.T) {
	t.Parallel()

	withOIDC := buildInboxTemplates("Memoh", false)
	if len(withOIDC) == 0 || withOIDC[0].alertKind != notifpub.SecurityAlertOAuthLinked || !strings.Contains(withOIDC[0].body, "oidc") {
		t.Fatalf("expected OIDC security alert when SkipCustomerOIDC=false, got %+v", withOIDC[0])
	}

	withoutOIDC := buildInboxTemplates("Memoh", true)
	if len(withoutOIDC) == 0 || withoutOIDC[0].alertKind != notifpub.SecurityAlertNewDeviceLogin || strings.Contains(strings.ToLower(withoutOIDC[0].body), "oidc") {
		t.Fatalf("expected generic sign-in security alert when SkipCustomerOIDC=true, got %+v", withoutOIDC[0])
	}
}

func TestSeededCustomerHandles(t *testing.T) {
	t.Parallel()

	gen := NewGenerator(DefaultSeed)
	refNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	spec, err := ResolveCoreSpec(ProfileRich, nil)
	if err != nil {
		t.Fatalf("ResolveCoreSpec: %v", err)
	}
	named := buildNamedCustomerPlans(gen, spec, refNow)
	users, _, _ := buildUserPool(gen, spec, refNow, named)

	if len(named) < 3 {
		t.Fatalf("expected at least 3 named customers, got %d", len(named))
	}
	if named[0].customer.Handle != "founder" {
		t.Fatalf("founder handle = %q, want founder", named[0].customer.Handle)
	}
	seenHandles := make(map[string]struct{}, len(users))
	hasTombstone := false
	for _, u := range users {
		if u.Status == StatusDeletedTombstone {
			hasTombstone = true
			if u.Handle != "" {
				t.Fatalf("tombstoned user %s must have empty handle, got %q", u.Email, u.Handle)
			}
			continue
		}
		if u.Handle == "" {
			t.Fatalf("non-tombstoned user %s (status=%s) must have a handle", u.Email, u.Status)
		}
		if u.Handle == "admin" {
			t.Fatalf("seeded handle must not use reserved word %q", u.Handle)
		}
		if _, dup := seenHandles[u.Handle]; dup {
			t.Fatalf("duplicate seeded handle %q", u.Handle)
		}
		seenHandles[u.Handle] = struct{}{}
	}
	if !hasTombstone {
		t.Fatal("expected at least one tombstoned seeded user to exercise nullable partial index")
	}
	if _, ok := seenHandles["team.admin"]; !ok {
		t.Fatalf("expected seeded handle team.admin in %v", seenHandles)
	}
	if _, ok := seenHandles["member"]; !ok {
		t.Fatalf("expected seeded handle member in %v", seenHandles)
	}
}
