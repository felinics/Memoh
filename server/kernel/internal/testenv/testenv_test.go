package testenv

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	outcomePass gateOutcome = iota
	outcomeSkip
	outcomeFatal
)

type (
	gateOutcome int

	gateSentinel struct {
		outcome gateOutcome
		message string
	}

	fakeTB struct {
		testing.TB
	}
)

func (f *fakeTB) Helper() {}

func (f *fakeTB) Skipf(format string, args ...any) {
	panic(gateSentinel{outcome: outcomeSkip, message: fmt.Sprintf(format, args...)})
}

func (f *fakeTB) Fatalf(format string, args ...any) {
	panic(gateSentinel{outcome: outcomeFatal, message: fmt.Sprintf(format, args...)})
}

func runGateCase(
	isShort bool,
	serviceName, envVar, forceEnvVar string,
	check func(string) error,
) (string, gateOutcome, string) {
	var (
		val     string
		outcome gateOutcome
		msg     string
	)
	func() {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			s, ok := r.(gateSentinel)
			if !ok {
				panic(r)
			}
			outcome = s.outcome
			msg = s.message
		}()
		val = requireIntegrationTarget(&fakeTB{}, func() bool { return isShort }, serviceName, envVar, forceEnvVar, check)
		outcome = outcomePass
	}()
	return val, outcome, msg
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{"127.0.0.1", "127.0.1.5", "::1", "[::1]", "::ffff:127.0.0.1", "localhost", "LOCALHOST"} {
		if !IsLoopbackHost(valid) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", " ", "0.0.0.0", "10.0.0.5", "192.168.1.10", "db.internal", "localhost.example.com", "postgres"} {
		if IsLoopbackHost(invalid) {
			t.Errorf("IsLoopbackHost(%q) = true, want false", invalid)
		}
	}
}

func TestIsIntegrationRequired(t *testing.T) {
	const (
		legacyEnv = "REQUIRE_INTEGRATION"
		customEnv = "CUSTOM_REQUIRE_INTEGRATION"
	)

	cases := []struct {
		name        string
		env         map[string]string
		extraEnvVar string
		want        bool
	}{
		{name: "unset_returns_false", want: false},
		{name: "canonical_env_enables_forced_mode", env: map[string]string{RequireIntegrationEnv: "1"}, want: true},
		{name: "canonical_env_non_one_returns_false", env: map[string]string{RequireIntegrationEnv: "0"}, want: false},
		{name: "legacy_env_does_not_enable_forced_mode", env: map[string]string{legacyEnv: "1"}, want: false},
		{name: "custom_extra_env_enables_forced_mode", env: map[string]string{customEnv: "1"}, extraEnvVar: customEnv, want: true},
		{name: "custom_extra_env_unset_returns_false", extraEnvVar: customEnv, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(RequireIntegrationEnv, "")
			t.Setenv(legacyEnv, "")
			t.Setenv(customEnv, "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			if got := IsIntegrationRequired(tc.extraEnvVar); got != tc.want {
				t.Fatalf("IsIntegrationRequired(%q) = %v, want %v", tc.extraEnvVar, got, tc.want)
			}
		})
	}
}

func TestGateMatrix(t *testing.T) {
	const targetEnv = "MEMOH_TEST_UNIT_TARGET"
	checkFail := func(string) error { return errors.New("unsafe target") }
	checkOK := func(string) error { return nil }

	cases := []struct {
		name        string
		isShort     bool
		forced      string
		targetVal   string
		check       func(string) error
		wantOutcome gateOutcome
		wantVal     string
		wantSubstr  string
	}{
		{
			name:        "short_unforced_skips_even_when_target_set",
			isShort:     true,
			targetVal:   "127.0.0.1:25432",
			check:       checkFail,
			wantOutcome: outcomeSkip,
			wantSubstr:  "-short",
		},
		{
			name:        "short_forced_with_valid_target_passes",
			isShort:     true,
			forced:      "1",
			targetVal:   "  127.0.0.1:25432  ",
			check:       checkOK,
			wantOutcome: outcomePass,
			wantVal:     "127.0.0.1:25432",
		},
		{
			name:        "unset_unforced_skips_with_hint",
			wantOutcome: outcomeSkip,
			wantSubstr:  "mise run test",
		},
		{
			name:        "unset_forced_fatals",
			forced:      "1",
			wantOutcome: outcomeFatal,
			wantSubstr:  targetEnv,
		},
		{
			name:        "set_invalid_unforced_always_fatals",
			targetVal:   "bad-target",
			check:       checkFail,
			wantOutcome: outcomeFatal,
			wantSubstr:  "unsafe target",
		},
		{
			name:        "set_invalid_forced_fatals",
			forced:      "1",
			targetVal:   "bad-target",
			check:       checkFail,
			wantOutcome: outcomeFatal,
			wantSubstr:  "unsafe target",
		},
		{
			name:        "set_valid_passes",
			targetVal:   "127.0.0.1:26379",
			check:       checkOK,
			wantOutcome: outcomePass,
			wantVal:     "127.0.0.1:26379",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(RequireIntegrationEnv, tc.forced)
			t.Setenv(targetEnv, tc.targetVal)

			gotVal, gotOutcome, gotMsg := runGateCase(tc.isShort, "postgres", targetEnv, "", tc.check)
			if gotOutcome != tc.wantOutcome {
				t.Fatalf("outcome = %v (msg=%q), want %v", gotOutcome, gotMsg, tc.wantOutcome)
			}
			if gotVal != tc.wantVal {
				t.Fatalf("val = %q, want %q", gotVal, tc.wantVal)
			}
			if tc.wantSubstr != "" && !strings.Contains(gotMsg, tc.wantSubstr) {
				t.Fatalf("msg = %q, want substring %q", gotMsg, tc.wantSubstr)
			}
		})
	}
}
