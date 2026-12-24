package domain_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestNormalizeHandle(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		in   string
		want string
	}{
		{in: "abc", want: "abc"},
		{in: "  @Alice_1  ", want: "alice_1"},
		{in: "founder", want: "founder"},
		{in: "alice.bob-01_x", want: "alice.bob-01_x"},
		{in: strings.Repeat("a", 32), want: strings.Repeat("a", 32)},
	}
	for _, tc := range validCases {
		got, err := domain.NormalizeHandle(tc.in)
		if err != nil {
			t.Fatalf("NormalizeHandle(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeHandle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalidCases := []struct {
		name          string
		in            string
		wantCode      string
		wantViolation string
	}{
		{name: "empty", in: "", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationRequired},
		{name: "whitespace_only", in: "   \t\n ", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationRequired},
		{name: "bare_at", in: "@", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "bare_at_with_spaces", in: "  @  ", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "double_at", in: "@@alice", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "too_short", in: "ab", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationMinLength},
		{name: "too_short_after_at", in: "@me", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationMinLength},
		{name: "too_long", in: strings.Repeat("a", 33), wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationMaxLength},
		{name: "leading_dot", in: ".alice", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "trailing_hyphen", in: "alice-", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "leading_underscore", in: "_alice", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "consecutive_dots", in: "alice..bob", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "consecutive_mixed_punct", in: "alice._bob", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "consecutive_hyphens", in: "alice--bob", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "non_ascii", in: "alíce", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "spaces_inside", in: "alice bob", wantCode: public.CodeInvalidInput, wantViolation: apperr.ViolationInvalidFormat},
		{name: "reserved_memoh", in: "Memoh", wantCode: public.CodeHandleReserved, wantViolation: apperr.ViolationNotAllowed},
		{name: "reserved_admin_with_at", in: "@ADMIN", wantCode: public.CodeHandleReserved, wantViolation: apperr.ViolationNotAllowed},
		{name: "reserved_well_known", in: "well-known", wantCode: public.CodeHandleReserved, wantViolation: apperr.ViolationNotAllowed},
		{name: "reserved_settings", in: "settings", wantCode: public.CodeHandleReserved, wantViolation: apperr.ViolationNotAllowed},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := domain.NormalizeHandle(tc.in)
			appErr := apperrtest.RequireError(t, err, apperr.KindInvalidInput, tc.wantCode)
			if len(appErr.Violations) != 1 || appErr.Violations[0].Field != "handle" || appErr.Violations[0].Code != tc.wantViolation {
				t.Fatalf("NormalizeHandle(%q) violations = %+v, want handle/%s", tc.in, appErr.Violations, tc.wantViolation)
			}
		})
	}
}

func TestDeriveHandleBaseAndGenerateUserHandle(t *testing.T) {
	t.Parallel()

	suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)

	cases := []struct {
		name           string
		displayName    string
		email          string
		wantBase       string
		wantCleanFirst bool
	}{
		{
			name:           "display_name_preferred_with_spaces",
			displayName:    "  Alice Lovelace  ",
			email:          "other@example.com",
			wantBase:       "alice-lovelace",
			wantCleanFirst: true,
		},
		{
			name:           "diacritics_and_apostrophes_normalized",
			displayName:    "Renée O'Connor",
			email:          "renee@example.com",
			wantBase:       "renee-oconnor",
			wantCleanFirst: true,
		},
		{
			name:           "consecutive_punctuation_and_edges_cleaned",
			displayName:    "--Alice..__--Dev--",
			email:          "alice@example.com",
			wantBase:       "alice.dev",
			wantCleanFirst: true,
		},
		{
			name:           "cjk_display_name_falls_back_to_email_local_part",
			displayName:    "张三",
			email:          "zhang.san+work@example.com",
			wantBase:       "zhang.sanwork",
			wantCleanFirst: true,
		},
		{
			name:           "blank_display_name_uses_email_local_part",
			displayName:    "   ",
			email:          "ada_king@example.com",
			wantBase:       "ada_king",
			wantCleanFirst: true,
		},
		{
			name:           "non_ascii_display_and_email_falls_back_to_user_with_suffix",
			displayName:    "李四",
			email:          "用户@example.com",
			wantBase:       "user",
			wantCleanFirst: false,
		},
		{
			name:           "short_base_gets_suffix_on_first_attempt",
			displayName:    "Al",
			email:          "al@example.com",
			wantBase:       "al",
			wantCleanFirst: false,
		},
		{
			name:           "reserved_base_gets_suffix_on_first_attempt",
			displayName:    "Admin",
			email:          "admin@example.com",
			wantBase:       "admin",
			wantCleanFirst: false,
		},
		{
			name:           "overlong_base_truncated_without_trailing_punct",
			displayName:    strings.Repeat("a", 24) + "." + strings.Repeat("b", 20),
			email:          "long@example.com",
			wantBase:       strings.Repeat("a", 24) + "." + strings.Repeat("b", 7),
			wantCleanFirst: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotBase := domain.DeriveHandleBase(tc.displayName, tc.email)
			if gotBase != tc.wantBase {
				t.Fatalf("DeriveHandleBase(%q, %q) = %q, want %q", tc.displayName, tc.email, gotBase, tc.wantBase)
			}

			first, err := domain.GenerateUserHandle(tc.displayName, tc.email, 0)
			if err != nil {
				t.Fatalf("GenerateUserHandle(attempt=0) error: %v", err)
			}
			if norm, normErr := domain.NormalizeHandle(first); normErr != nil || norm != first {
				t.Fatalf("GenerateUserHandle(attempt=0) = %q failed NormalizeHandle: (%q, %v)", first, norm, normErr)
			}
			if tc.wantCleanFirst {
				if first != tc.wantBase {
					t.Fatalf("GenerateUserHandle(attempt=0) = %q, want clean %q", first, tc.wantBase)
				}
			} else {
				wantPrefix := tc.wantBase + "-"
				if !strings.HasPrefix(first, wantPrefix) {
					t.Fatalf("GenerateUserHandle(attempt=0) = %q, want prefix %q", first, wantPrefix)
				}
				if suffix := strings.TrimPrefix(first, wantPrefix); !suffixPattern.MatchString(suffix) {
					t.Fatalf("GenerateUserHandle(attempt=0) suffix %q did not match Crockford Base32", suffix)
				}
			}

			retry, err := domain.GenerateUserHandle(tc.displayName, tc.email, 1)
			if err != nil {
				t.Fatalf("GenerateUserHandle(attempt=1) error: %v", err)
			}
			if norm, normErr := domain.NormalizeHandle(retry); normErr != nil || norm != retry {
				t.Fatalf("GenerateUserHandle(attempt=1) = %q failed NormalizeHandle: (%q, %v)", retry, norm, normErr)
			}
			if idx := strings.LastIndexByte(retry, '-'); idx <= 0 || !suffixPattern.MatchString(retry[idx+1:]) {
				t.Fatalf("GenerateUserHandle(attempt=1) = %q missing 6-char Crockford Base32 suffix", retry)
			}
		})
	}
}
