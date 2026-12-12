package httpkit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestParseActOnBehalfOfHeaderRejectsControlAndFormatRunes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
	}{
		{name: "nul_control", value: "lark:ou_1\x00bad"},
		{name: "del_control", value: "lark:ou_1\x7fbad"},
		{name: "c1_control", value: "lark:ou_1\u0085bad"},
		{name: "rtl_override", value: "lark:ou_\u202Egnp.exe"},
		{name: "ltr_override", value: "lark:ou_\u202Dadmin"},
		{name: "rtl_isolate", value: "lark:ou_\u2067admin\u2069"},
		{name: "zero_width_space_joiner", value: "lark:ou\u200D_admin"},
		{name: "zero_width_non_joiner", value: "lark:ou\u200C_admin"},
		{name: "rtl_mark", value: "lark:ou_\u200Fadmin"},
		{name: "byte_order_mark", value: "\uFEFFlark:ou_admin"},
		{name: "soft_hyphen", value: "lark:ou\u00AD_admin"},
		{name: "line_separator", value: "lark:ou_1\u2028admin"},
		{name: "paragraph_separator", value: "lark:ou_1\u2029admin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
			req.Header.Set(httpkit.HeaderActOnBehalfOf, tc.value)
			got, err := httpkit.ParseActOnBehalfOfHeader(req)
			if got != "" {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) returned value %q, want empty", tc.value, got)
			}
			_ = apperrtest.RequireCode(t, err, httpkit.CodeInvalidActOnBehalfOfHeader)
			_ = apperrtest.RequireViolation(t, err, httpkit.HeaderActOnBehalfOf, apperr.ViolationInvalidCharacters)
		})
	}
}

func TestParseActOnBehalfOfHeaderAcceptsPrintableUnicode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "ascii", value: "lark:ou_operator_1", want: "lark:ou_operator_1"},
		{name: "trimmed", value: "  telegram:42  ", want: "telegram:42"},
		{name: "latin_accent", value: "lark:op\u00e9rateur", want: "lark:op\u00e9rateur"},
		{name: "email", value: "ops@example.com", want: "ops@example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
			req.Header.Set(httpkit.HeaderActOnBehalfOf, tc.value)
			got, err := httpkit.ParseActOnBehalfOfHeader(req)
			if err != nil {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) error = %v", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}
