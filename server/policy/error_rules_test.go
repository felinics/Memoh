package policy_test

import (
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/policy"
)

const (
	ruleNoErrorLeakInAppErr           = "rule3_no_error_leak_in_apperr"
	ruleInvalidInputRequiresViolation = "rule3_invalid_input_requires_violation"
)

func TestErrorRulesInMemory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		files    map[string]string
		wantRule string
	}{
		{
			name: "allows_typed_invalid_input_constructors_and_validator",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/ok.go": `package service

import (
	"strconv"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func check(cause error, maxLen int) error {
	if maxLen < 0 {
		return apperr.FieldError("iam.invalid_input", "invalid name", "name", apperr.ViolationRequired, "name is required")
	}
	if maxLen == 0 {
		return apperr.FieldErrorWithParams("iam.invalid_input", "too long", "name", apperr.ViolationMaxLength, "exceeds max length", map[string]string{"max": strconv.Itoa(maxLen)})
	}
	if cause != nil {
		return apperr.WrapFieldError(cause, "iam.invalid_input", "bad payload", "payload", apperr.ViolationInvalidSyntax, "payload cannot be parsed")
	}
	v := apperr.NewValidator("iam.invalid_input", "invalid request")
	v.Add("email", apperr.ViolationRequired, "email is required")
	v.AddWithParams("reason", apperr.ViolationMinLength, "too short", map[string]string{"min": "4"})
	if v.HasErrors() {
		return v.Err()
	}
	return apperr.InvalidInput("iam.invalid_input", "bad input", apperr.FieldViolation{
		Field:       "slug",
		Code:        apperr.ViolationInvalidFormat,
		Description: "slug format is invalid",
	})
}

func checkSliceAndWrap(cause error) error {
	vs := []apperr.FieldViolation{
		{Field: "email", Code: apperr.ViolationInvalidFormat, Description: "bad email"},
	}
	return apperr.WrapInvalidInput(cause, "iam.invalid_input", "bad input", vs[0])
}
`,
			},
		},
		{
			name: "allows_chained_with_violation_on_new_and_wrap",
			files: map[string]string{
				"server/kernel/rpckit/ok.go": `package rpckit

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func check(cause error) error {
	if cause != nil {
		return apperr.Wrap(cause, apperr.KindInvalidInput, "rpc.invalid", "bad request").
			WithField("stage", "decode").
			WithViolationParams("body", apperr.ViolationMaxDepth, "too deep", map[string]string{"max": "32"})
	}
	return apperr.New(apperr.KindInvalidInput, "rpc.invalid", "bad request").
		WithViolations(apperr.FieldViolation{Field: "body", Code: apperr.ViolationInvalidSyntax, Description: "malformed"})
}
`,
			},
		},
		{
			name: "allows_non_invalid_input_and_unrelated_add_method",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/other.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

type recorder struct{}

func (recorder) Add(a, b, c string) {}

func check(r recorder) error {
	r.Add("", "", "")
	return apperr.New(apperr.KindConflict, "iam.conflict", "already exists")
}
`,
			},
		},
		{
			name: "skips_invalid_input_rule_in_test_files_and_apperr_pkg",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/ok_test.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func helper() error {
	return apperr.New(apperr.KindInvalidInput, "iam.test", "synthetic test error")
}
`,
				"server/kernel/apperr/apperrtest/helper.go": `package apperrtest

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func emptyViolation() apperr.FieldViolation {
	return apperr.FieldViolation{}
}
`,
			},
		},
		{
			name: "rejects_bare_apperr_new_kind_invalid_input",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.New(apperr.KindInvalidInput, "iam.invalid_input", "missing email")
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_package_var_bare_kind_invalid_input",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_var.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

var errBad = apperr.New(apperr.KindInvalidInput, "iam.invalid_input", "bad")
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_bare_apperr_wrap_kind_invalid_input",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_wrap.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	return apperr.Wrap(err, apperr.KindInvalidInput, "iam.invalid_input", "bad input")
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_new_kind_invalid_input_chained_only_with_field_or_empty_violations",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_chain.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.New(apperr.KindInvalidInput, "iam.invalid_input", "bad").WithField("k", "v").WithViolations()
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_apperr_error_literal_kind_invalid_input_without_violations",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_lit.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return &apperr.Error{Kind: apperr.KindInvalidInput, Code: "iam.invalid_input", Message: "bad"}
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_empty_field_in_field_error",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_field.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.FieldError("iam.invalid_input", "bad", "", apperr.ViolationRequired, "missing")
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_empty_violation_code_in_field_error_with_params",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_vcode.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.FieldErrorWithParams("iam.invalid_input", "bad", "email", "   ", "bad email", map[string]string{"min": "1"})
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_empty_field_in_wrap_field_error",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_wrap_field.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	return apperr.WrapFieldError(err, "iam.invalid_input", "bad", "", apperr.ViolationInvalidFormat, "bad")
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_empty_field_in_with_violation_and_params",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_with_v.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.New(apperr.KindConflict, "iam.conflict", "conflict").WithViolation("", apperr.ViolationConflict, "conflict")
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_empty_field_in_chained_and_param_validator",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_val.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func helper(v *apperr.Validator) {
	v.AddWithParams("email", "", "bad", map[string]string{"min": "1"})
}

func bad() error {
	return apperr.NewValidator("iam.invalid_input", "bad").Add("", apperr.ViolationRequired, "missing").Err()
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_incomplete_or_empty_field_violation_literal",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_fv_lit.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	vs := []apperr.FieldViolation{
		{Field: "email"},
	}
	return apperr.InvalidInput("iam.invalid_input", "bad", vs[0])
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_error_leak_in_field_error_description",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_desc.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	return apperr.FieldError("iam.invalid_input", "invalid email", "email", apperr.ViolationInvalidFormat, err.Error())
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_in_field_error_with_params_map",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_params.go": `package service

import (
	"fmt"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func bad(parseErr error) error {
	params := map[string]string{"detail": fmt.Sprintf("%v", parseErr)}
	return apperr.FieldErrorWithParams("iam.invalid_input", "invalid input", "payload", apperr.ViolationInvalidSyntax, "invalid syntax", params)
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_in_wrap_field_error_and_wrap_invalid_input_cause",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_wrap.go": `package service

import (
	"fmt"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func bad(raw error) error {
	return apperr.WrapInvalidInput(raw, "iam.invalid_input", "bad input", apperr.FieldViolation{
		Field:       "body",
		Code:        apperr.ViolationInvalidSyntax,
		Description: fmt.Sprintf("decode failed: %v", raw),
	})
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_in_new_validator_and_validator_add",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_val.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	v := apperr.NewValidator("iam.invalid_input", "bad input")
	v.Add("email", apperr.ViolationInvalidFormat, "bad: "+err.Error())
	return v.Err()
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_in_with_violation_params",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_with_vp.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	return apperr.New(apperr.KindConflict, "iam.conflict", "conflict").
		WithViolationParams("email", apperr.ViolationConflict, "conflict", map[string]string{"raw": err.Error()})
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_in_with_field_direct_and_formatted",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_with_field.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad(err error) error {
	return apperr.New(apperr.KindInternal, "iam.fail", "failed").WithField("detail", err)
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_error_leak_via_fmt_appendf",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/leak_appendf.go": `package service

import (
	"fmt"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func bad(cause error) error {
	msg := string(fmt.Appendf(nil, "upstream: %v", cause))
	return apperr.New(apperr.KindDependency, "iam.upstream", msg)
}
`,
			},
			wantRule: ruleNoErrorLeakInAppErr,
		},
		{
			name: "rejects_empty_field_on_same_package_new_validator_helper",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_local_val.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func NewValidator(msg string) *apperr.Validator {
	return apperr.NewValidator("iam.invalid_input", msg)
}

func bad() error {
	v := NewValidator("invalid")
	v.Add("", apperr.ViolationRequired, "missing")
	return v.Err()
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
		{
			name: "rejects_with_violations_nil_or_empty_slice_bypass",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_nil_vs.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func bad() error {
	return apperr.New(apperr.KindInvalidInput, "iam.invalid_input", "bad").WithViolations(nil...)
}
`,
			},
			wantRule: ruleInvalidInputRequiresViolation,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := policy.Check(tc.files, policy.Rules{
				Module:      ossModulePath,
				ContextDirs: []string{"server/domains", "server/bootstrap"},
				ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
			})
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}

			if tc.wantRule == "" {
				if len(got) > 0 {
					t.Fatalf("expected 0 violations, got %v", got)
				}
				return
			}

			if !slices.ContainsFunc(got, func(v policy.Violation) bool { return v.Rule == tc.wantRule }) {
				t.Fatalf("expected violation matching %q, got %v", tc.wantRule, got)
			}
		})
	}
}
