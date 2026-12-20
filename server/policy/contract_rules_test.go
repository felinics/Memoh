package policy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestCheckProtoAuthDescriptorsSiteV1(t *testing.T) {
	t.Parallel()

	if violations := CheckProtoAuthDescriptors(sitev1.File_memoh_site_v1_site_proto); len(violations) != 0 {
		t.Fatalf("expected 0 violations for sitev1, got %v", violations)
	}
	sd := sitev1.File_memoh_site_v1_site_proto.Services().ByName("SiteService")
	if violations := CheckServiceAuthForPlane(sd, commonv1.Plane_PLANE_CUSTOMER); len(violations) != 0 {
		t.Fatalf("expected SiteService to match PLANE_CUSTOMER, got %v", violations)
	}
	if violations := CheckServiceAuthForPlane(sd, commonv1.Plane_PLANE_STAFF); len(violations) == 0 {
		t.Fatal("expected SiteService checked against PLANE_STAFF to produce violation")
	}
}

func TestCheckServiceDescriptorAuthMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		svcRule   *commonv1.ServiceAuthRule
		methods   []rpckittest.MethodSpec
		wantValid bool
	}{
		{
			name: "valid_customer_service_all_axes",
			svcRule: &commonv1.ServiceAuthRule{
				Plane: commonv1.Plane_PLANE_CUSTOMER,
			},
			methods: []rpckittest.MethodSpec{
				{
					Name: "PublicPing",
					Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				},
				{
					Name:    "PublicCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "public_captcha_action"},
				},
				{
					Name: "SessionAccount",
					Auth: &commonv1.MethodAuthRule{
						Auth:  commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope: commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
					},
					Captcha: &commonv1.CaptchaRule{Action: "account_human_action"},
				},
				{
					Name: "TenantHumanCaptcha",
					Auth: &commonv1.MethodAuthRule{
						Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:      commonv1.AuthScope_AUTH_SCOPE_TENANT,
						Permission: "iam:tenant:write",
					},
					Captcha: &commonv1.CaptchaRule{Action: "tenant_human_action"},
				},
				{
					Name: "MachineAccount",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
						AllowMachine: true,
						Permission:   "iam:self:read",
					},
				},
				{
					Name: "TenantOp",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
						AllowMachine: true,
						Permission:   "iam:tenant:read",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid_staff_service",
			svcRule: &commonv1.ServiceAuthRule{
				Plane: commonv1.Plane_PLANE_STAFF,
			},
			methods: []rpckittest.MethodSpec{
				{Name: "StaffLogin", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
				{Name: "StaffSession", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED}},
				{
					Name: "StaffWrite",
					Auth: &commonv1.MethodAuthRule{
						Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Permission: "staff:iam:write",
					},
				},
			},
			wantValid: true,
		},
		{
			name: "valid_internal_service",
			svcRule: &commonv1.ServiceAuthRule{
				Plane: commonv1.Plane_PLANE_INTERNAL,
			},
			methods: []rpckittest.MethodSpec{
				{Name: "Sync", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED}},
			},
			wantValid: true,
		},
		{
			name:    "rejects_missing_service_auth",
			svcRule: nil,
			methods: []rpckittest.MethodSpec{
				{Name: "Ping", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
			},
		},
		{
			name:    "rejects_unspecified_service_plane",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_UNSPECIFIED},
			methods: []rpckittest.MethodSpec{
				{Name: "Ping", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
			},
		},
		{
			name:    "rejects_missing_method_auth",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{Name: "Ping"},
			},
		},
		{
			name:    "rejects_public_on_internal_plane",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			methods: []rpckittest.MethodSpec{
				{Name: "BadPublic", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}},
			},
		},
		{
			name:    "rejects_public_with_permission",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{Name: "BadPublic", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, Permission: "iam:tenant:read"}},
			},
		},
		{
			name:    "rejects_internal_with_permission",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			methods: []rpckittest.MethodSpec{
				{Name: "BadInternal", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "staff:read"}},
			},
		},
		{
			name:    "rejects_staff_with_allow_machine_or_non_staff_perm",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
			methods: []rpckittest.MethodSpec{
				{Name: "BadStaff", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, Permission: "iam:tenant:read"}},
			},
		},
		{
			name:    "rejects_customer_missing_scope",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{Name: "BadCustomer", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED}},
			},
		},
		{
			name:    "rejects_customer_account_session_only_with_permission",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name: "BadAccount",
					Auth: &commonv1.MethodAuthRule{
						Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:      commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
						Permission: "iam:self:read",
					},
				},
			},
		},
		{
			name:    "rejects_customer_tenant_with_reserved_authenticated_permission",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name: "BadTenant",
					Auth: &commonv1.MethodAuthRule{
						Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:      commonv1.AuthScope_AUTH_SCOPE_TENANT,
						Permission: "authenticated",
					},
				},
			},
		},
		{
			name:    "rejects_captcha_on_allow_machine_account_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name: "BadMachineAccountCaptcha",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
						AllowMachine: true,
						Permission:   "iam:self:write",
					},
					Captcha: &commonv1.CaptchaRule{Action: "bad_machine_account"},
				},
			},
		},
		{
			name:    "rejects_captcha_on_allow_machine_tenant_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name: "BadMachineTenantCaptcha",
					Auth: &commonv1.MethodAuthRule{
						Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
						AllowMachine: true,
						Permission:   "iam:tenant:write",
					},
					Captcha: &commonv1.CaptchaRule{Action: "bad_machine_tenant"},
				},
			},
		},
		{
			name:    "rejects_captcha_on_server_streaming_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:            "BadServerStreamCaptcha",
					Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha:         &commonv1.CaptchaRule{Action: "bad_server_stream"},
					ServerStreaming: true,
				},
			},
		},
		{
			name:    "rejects_captcha_on_client_streaming_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:            "BadClientStreamCaptcha",
					Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha:         &commonv1.CaptchaRule{Action: "bad_client_stream"},
					ClientStreaming: true,
				},
			},
		},
		{
			name:    "rejects_captcha_on_staff_public_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "StaffPublicCaptcha",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "staff_login"},
				},
			},
		},
		{
			name:    "rejects_captcha_on_internal_method",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "InternalCaptcha",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED},
					Captcha: &commonv1.CaptchaRule{Action: "internal_sync"},
				},
			},
		},
		{
			name:    "rejects_captcha_with_empty_action",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "EmptyCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{},
				},
			},
		},
		{
			name:    "rejects_captcha_with_whitespace_action",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "WhitespaceCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: " send_email_otp "},
				},
			},
		},
		{
			name:    "rejects_captcha_with_invalid_action_syntax",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "UppercaseCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "SendEmailOTP"},
				},
			},
		},
		{
			name:    "rejects_captcha_with_too_short_action",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "SingleCharCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "a"},
				},
			},
		},
		{
			name:    "rejects_captcha_with_too_long_action",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "OverlongCaptchaAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: strings.Repeat("a", 65)},
				},
			},
		},
		{
			name:    "rejects_duplicate_captcha_action_within_service",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{
					Name:    "FirstAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "shared_action"},
				},
				{
					Name:    "SecondAction",
					Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
					Captcha: &commonv1.CaptchaRule{Action: "shared_action"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
				Package: "memoh.demo.v1",
				Name:    "DemoService",
				Auth:    tc.svcRule,
				Methods: tc.methods,
			})
			violations := CheckServiceDescriptorAuth(sd)
			if tc.wantValid && len(violations) != 0 {
				t.Fatalf("expected 0 violations, got %v", violations)
			}
			if !tc.wantValid && len(violations) == 0 {
				t.Fatal("expected at least one rule8_proto_auth_contract violation, got 0")
			}
		})
	}
}

func TestCheckProtoAuthDescriptorsRejectsDuplicateCaptchaActionAcrossServices(t *testing.T) {
	t.Parallel()

	fdA := rpckittest.BuildFileDescriptor(t, "memoh.alpha.v1", rpckittest.ServiceSpec{
		Name: "AlphaService",
		Auth: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name:    "SubmitAlpha",
				Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				Captcha: &commonv1.CaptchaRule{Action: "submit_form"},
			},
		},
	})
	fdB := rpckittest.BuildFileDescriptor(t, "memoh.beta.v1", rpckittest.ServiceSpec{
		Name: "BetaService",
		Auth: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
		Methods: []rpckittest.MethodSpec{
			{
				Name:    "SubmitBeta",
				Auth:    &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
				Captcha: &commonv1.CaptchaRule{Action: "submit_form"},
			},
		},
	})

	// Passing the same descriptor twice for the same procedure is idempotent.
	if violations := CheckProtoAuthDescriptors(fdA, fdA); len(violations) != 0 {
		t.Fatalf("expected 0 violations when re-checking identical descriptor, got %v", violations)
	}

	violations := CheckProtoAuthDescriptors(fdA, fdB)
	if len(violations) != 1 {
		t.Fatalf("expected 1 duplicate captcha action violation across services, got %d: %v", len(violations), violations)
	}
	if violations[0].Rule != ruleProtoAuthContract || !strings.Contains(violations[0].Message, "submit_form") {
		t.Fatalf("unexpected violation: %v", violations[0])
	}
}

func TestContractPathsIncludeSPI(t *testing.T) {
	t.Parallel()

	if !isContractImportPath(modulePath+"/server/domains/iam/spi", modulePath, true) {
		t.Fatal("expected server/domains/iam/spi to be checked as contract import path")
	}
	if !isContractImportPath(modulePath+"/cli/clikit", modulePath, true) {
		t.Fatal("expected cli/clikit to be checked as contract import path")
	}
	if !isContractRelDir("server/domains/notifications/spi", true) {
		t.Fatal("expected server/domains/notifications/spi to be checked as contract rel dir")
	}
	if !isContractRelDir("cli/clikit", true) {
		t.Fatal("expected cli/clikit to be checked as contract rel dir")
	}
	if isContractRelDir("server/domains/iam/internal/service/auth", true) {
		t.Fatal("did not expect internal package to be treated as contract rel dir")
	}
}

func TestCheckProtoPackageNaming(t *testing.T) {
	t.Parallel()

	t.Run("accepts_valid_memoh_packages", func(t *testing.T) {
		t.Parallel()

		valid := []protoreflect.FileDescriptor{
			sitev1.File_memoh_site_v1_site_proto,
			rpckittest.BuildFileDescriptor(t, "memoh.iam.v1"),
			rpckittest.BuildFileDescriptor(t, "memoh.iam.authz.v1"),
			rpckittest.BuildFileDescriptor(t, "memoh.template.render.v1"),
		}
		if violations := CheckProtoPackageNaming(valid...); len(violations) != 0 {
			t.Fatalf("expected 0 violations, got %v", violations)
		}
	})

	t.Run("rejects_missing_memoh_prefix", func(t *testing.T) {
		t.Parallel()

		for _, pkg := range []string{"", "iam.v1", "site.v1", "memoh", "other.site.v1"} {
			fd := rpckittest.BuildFileDescriptor(t, pkg)
			violations := CheckProtoPackageNaming(fd)
			if len(violations) == 0 {
				t.Errorf("expected rule_proto_package_naming violation for package %q, got 0", pkg)
				continue
			}
			if !slices.ContainsFunc(violations, func(v Violation) bool { return v.Rule == ruleProtoPackageNaming }) {
				t.Errorf("expected rule %q for package %q, got %v", ruleProtoPackageNaming, pkg, violations)
			}
		}
	})

	t.Run("rejects_cross_language_reserved_keyword_segments", func(t *testing.T) {
		t.Parallel()

		reserved := []string{
			"internal", "private", "public", "protected", "default",
			"class", "interface", "enum", "std", "package", "import",
			"struct", "switch", "case", "type", "var", "func", "const", "return",
		}
		for _, kw := range reserved {
			pkg := "memoh.iam." + kw + ".v1"
			fd := rpckittest.BuildFileDescriptor(t, pkg)
			violations := CheckProtoPackageNaming(fd)
			if len(violations) == 0 {
				t.Errorf("expected violation for reserved segment %q in %q, got 0", kw, pkg)
				continue
			}
			v := violations[0]
			if v.Rule != ruleProtoPackageNaming {
				t.Errorf("got rule %q, want %q", v.Rule, ruleProtoPackageNaming)
			}
			if !strings.Contains(v.Message, "api/proto-internal/") || !strings.Contains(v.Message, "memoh.iam.authz.v1") {
				t.Errorf("expected actionable message pointing to api/proto-internal/ and memoh.iam.authz.v1, got %q", v.Message)
			}
		}
	})

	t.Run("enforced_by_check_proto_auth_descriptors", func(t *testing.T) {
		t.Parallel()

		fd := rpckittest.BuildFileDescriptor(t, "memoh.iam.internal.v1")
		violations := CheckProtoAuthDescriptors(fd)
		if !slices.ContainsFunc(violations, func(v Violation) bool { return v.Rule == ruleProtoPackageNaming }) {
			t.Fatalf("expected CheckProtoAuthDescriptors to enforce %q, got %v", ruleProtoPackageNaming, violations)
		}
	})
}

func writeTestProto(t *testing.T, root, relPath, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestCheckProtoSources(t *testing.T) {
	t.Parallel()

	t.Run("accepts_clean_proto_trees_and_ignores_commented_package_examples", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeTestProto(t, root, "memoh/iam/authz/v1/authz.proto", `syntax = "proto3";
// Example legacy line: package iam.internal.v1;
/*
package bad.public.v1;
*/
package memoh.iam.authz.v1;

message CheckRequest {}
message CheckResponse {}
`)
		if violations := CheckProtoSources(root); len(violations) != 0 {
			t.Fatalf("expected 0 violations, got %v", violations)
		}
	})

	t.Run("rejects_buf_lint_ignore_request_and_response_standard_name", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeTestProto(t, root, "memoh/demo/v1/demo.proto", `syntax = "proto3";
package memoh.demo.v1;

service DemoService {
  // buf:lint:ignore RPC_REQUEST_STANDARD_NAME
  rpc Alpha(Foo) returns (AlphaResponse);
  // buf:lint:ignore OTHER_RULE RPC_RESPONSE_STANDARD_NAME
  rpc Beta(BetaRequest) returns (Bar);
  /* buf:lint:ignore RPC_REQUEST_STANDARD_NAME RPC_RESPONSE_STANDARD_NAME */
  rpc Gamma(Foo) returns (Bar);
}
`)
		violations := CheckProtoSources(root)
		if len(violations) != 4 {
			t.Fatalf("expected 4 buf:lint:ignore violations, got %d: %v", len(violations), violations)
		}
		for _, v := range violations {
			if v.Rule != ruleProtoPackageNaming {
				t.Errorf("got rule %q, want %q (%v)", v.Rule, ruleProtoPackageNaming, v)
			}
		}
	})

	t.Run("rejects_bad_package_declarations_and_missing_package", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeTestProto(t, root, "bad_prefix/v1/a.proto", "syntax = \"proto3\";\npackage iam.v1;\n")
		writeTestProto(t, root, "memoh/iam/internal/v1/b.proto", "syntax = \"proto3\";\npackage memoh.iam.internal.v1;\n")
		writeTestProto(t, root, "memoh/demo/default/v1/c.proto", "syntax = \"proto3\";\npackage memoh.demo.default.v1;\n")
		writeTestProto(t, root, "memoh/demo/v1/missing.proto", "syntax = \"proto3\";\nmessage Empty {}\n")

		violations := CheckProtoSources(root)
		if len(violations) != 4 {
			t.Fatalf("expected 4 package naming violations, got %d: %v", len(violations), violations)
		}
		for _, v := range violations {
			if v.Rule != ruleProtoPackageNaming {
				t.Errorf("got rule %q, want %q (%v)", v.Rule, ruleProtoPackageNaming, v)
			}
		}
	})

	t.Run("reports_violation_for_missing_proto_root", func(t *testing.T) {
		t.Parallel()

		missing := filepath.Join(t.TempDir(), "does-not-exist")
		violations := CheckProtoSources(missing)
		if len(violations) != 1 || violations[0].Rule != ruleProtoPackageNaming {
			t.Fatalf("expected 1 rule_proto_package_naming violation for missing root, got %v", violations)
		}
	})
}

func TestCheckProtoPackagePrefixes(t *testing.T) {
	t.Parallel()

	t.Run("accepts_clean_roots_matching_required_and_avoiding_forbidden", func(t *testing.T) {
		t.Parallel()

		corePublic := t.TempDir()
		coreInternal := t.TempDir()
		extRoot := t.TempDir()

		writeTestProto(t, corePublic, "memoh/iam/v1/auth.proto", `syntax = "proto3";
// package memoh.ext.v1;
/* package other.v1; */
package memoh.iam.v1;
`)
		writeTestProto(t, corePublic, "memoh/extender/v1/extender.proto", "syntax = \"proto3\";\npackage memoh.extender.v1;\n")
		writeTestProto(t, coreInternal, "memoh/iam/authz/v1/authz.proto", "syntax = \"proto3\";\npackage memoh.iam.authz.v1;\n")
		writeTestProto(t, extRoot, "memoh/ext/alpha/v1/alpha.proto", "syntax = \"proto3\";\npackage memoh.ext.alpha.v1;\n")
		writeTestProto(t, extRoot, "memoh/ext/beta/v1alpha1/beta.proto", "syntax = \"proto3\";\npackage memoh.ext.beta.v1alpha1;\n")

		if violations := CheckProtoPackagePrefixes("memoh.", []string{"memoh.ext."}, corePublic, coreInternal); len(violations) != 0 {
			t.Fatalf("expected 0 violations for core roots, got %v", violations)
		}
		if violations := CheckProtoPackagePrefixes("memoh.ext.", nil, extRoot); len(violations) != 0 {
			t.Fatalf("expected 0 violations for extension root, got %v", violations)
		}
	})

	t.Run("rejects_forbidden_subprefix_and_exact_forbidden_prefix", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeTestProto(t, root, "memoh/ext/alpha/v1/alpha.proto", "syntax = \"proto3\";\npackage memoh.ext.alpha.v1;\n")
		writeTestProto(t, root, "memoh/ext/root.proto", "syntax = \"proto3\";\npackage memoh.ext;\n")

		violations := CheckProtoPackagePrefixes("memoh.", []string{"memoh.ext."}, root)
		if len(violations) != 2 {
			t.Fatalf("expected 2 forbidden-prefix violations, got %d: %v", len(violations), violations)
		}
		for _, v := range violations {
			if v.Rule != ruleProtoPackagePrefix {
				t.Errorf("got rule %q, want %q (%v)", v.Rule, ruleProtoPackagePrefix, v)
			}
		}
	})

	t.Run("rejects_missing_required_prefix_and_missing_package_decl", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		writeTestProto(t, root, "memoh/demo/v1/a.proto", "syntax = \"proto3\";\npackage memoh.demo.v1;\n")
		writeTestProto(t, root, "memoh/ext/bare.proto", "syntax = \"proto3\";\npackage memoh.ext;\n")
		writeTestProto(t, root, "memoh/ext/missing.proto", "syntax = \"proto3\";\nmessage Empty {}\n")

		violations := CheckProtoPackagePrefixes("memoh.ext.", nil, root)
		if len(violations) != 3 {
			t.Fatalf("expected 3 required-prefix violations, got %d: %v", len(violations), violations)
		}
		for _, v := range violations {
			if v.Rule != ruleProtoPackagePrefix {
				t.Errorf("got rule %q, want %q (%v)", v.Rule, ruleProtoPackagePrefix, v)
			}
		}
	})

	t.Run("reports_violation_for_missing_proto_root", func(t *testing.T) {
		t.Parallel()

		missing := filepath.Join(t.TempDir(), "does-not-exist")
		violations := CheckProtoPackagePrefixes("memoh.", nil, missing)
		if len(violations) != 1 || violations[0].Rule != ruleProtoPackagePrefix {
			t.Fatalf("expected 1 %s violation for missing root, got %v", ruleProtoPackagePrefix, violations)
		}
	})
}

func TestCheckProtoRootCollisions(t *testing.T) {
	t.Parallel()

	t.Run("accepts_disjoint_roots_with_multifile_packages", func(t *testing.T) {
		t.Parallel()

		leftPublic := t.TempDir()
		leftInternal := t.TempDir()
		rightPublic := t.TempDir()
		rightInternal := t.TempDir()

		writeTestProto(t, leftPublic, "memoh/iam/v1/account.proto", "syntax = \"proto3\";\npackage memoh.iam.v1;\n")
		writeTestProto(t, leftPublic, "memoh/iam/v1/auth.proto", "syntax = \"proto3\";\npackage memoh.iam.v1;\n")
		writeTestProto(t, leftInternal, "memoh/iam/authz/v1/authz.proto", "syntax = \"proto3\";\npackage memoh.iam.authz.v1;\n")
		writeTestProto(t, rightPublic, "memoh/ext/alpha/v1/types.proto", "syntax = \"proto3\";\npackage memoh.ext.alpha.v1;\n")
		writeTestProto(t, rightPublic, "memoh/ext/alpha/v1/service.proto", "syntax = \"proto3\";\npackage memoh.ext.alpha.v1;\n")
		writeTestProto(t, rightInternal, "memoh/ext/alpha/sync/v1/sync.proto", "syntax = \"proto3\";\npackage memoh.ext.alpha.sync.v1;\n")

		violations := CheckProtoRootCollisions(
			[]string{leftPublic, leftInternal},
			[]string{rightPublic, rightInternal},
		)
		if len(violations) != 0 {
			t.Fatalf("expected 0 collision violations, got %v", violations)
		}
	})

	t.Run("rejects_overlapping_relative_path_across_roots", func(t *testing.T) {
		t.Parallel()

		leftRoot := t.TempDir()
		rightRoot := t.TempDir()
		writeTestProto(t, leftRoot, "memoh/demo/v1/demo.proto", "syntax = \"proto3\";\npackage memoh.demo.v1;\n")
		writeTestProto(t, rightRoot, "memoh/demo/v1/demo.proto", "syntax = \"proto3\";\npackage memoh.ext.demo.v1;\n")

		violations := CheckProtoRootCollisions([]string{leftRoot}, []string{rightRoot})
		if len(violations) != 1 {
			t.Fatalf("expected 1 path collision violation, got %d: %v", len(violations), violations)
		}
		if violations[0].Rule != ruleProtoRootCollision || !strings.Contains(violations[0].Message, "memoh/demo/v1/demo.proto") {
			t.Fatalf("unexpected collision violation: %v", violations[0])
		}
	})

	t.Run("rejects_overlapping_package_across_roots", func(t *testing.T) {
		t.Parallel()

		leftRoot := t.TempDir()
		rightRoot := t.TempDir()
		writeTestProto(t, leftRoot, "memoh/demo/v1/a.proto", "syntax = \"proto3\";\npackage memoh.demo.v1;\n")
		writeTestProto(t, rightRoot, "memoh/ext/demo/v1/b.proto", "syntax = \"proto3\";\npackage memoh.demo.v1;\n")

		violations := CheckProtoRootCollisions([]string{leftRoot}, []string{rightRoot})
		if len(violations) != 1 {
			t.Fatalf("expected 1 package collision violation, got %d: %v", len(violations), violations)
		}
		if violations[0].Rule != ruleProtoRootCollision || !strings.Contains(violations[0].Message, "memoh.demo.v1") {
			t.Fatalf("unexpected collision violation: %v", violations[0])
		}
	})

	t.Run("rejects_duplicates_within_left_and_right_roots", func(t *testing.T) {
		t.Parallel()

		leftA := t.TempDir()
		leftB := t.TempDir()
		rightA := t.TempDir()

		writeTestProto(t, leftA, "memoh/iam/v1/account.proto", "syntax = \"proto3\";\npackage memoh.iam.v1;\n")
		writeTestProto(t, leftA, "memoh/common/v1/shared.proto", "syntax = \"proto3\";\npackage memoh.common.v1;\n")
		writeTestProto(t, leftB, "memoh/iam/extra/v1/extra.proto", "syntax = \"proto3\";\npackage memoh.iam.v1;\n")
		writeTestProto(t, leftB, "memoh/common/v1/shared.proto", "syntax = \"proto3\";\npackage memoh.common.alt.v1;\n")

		writeTestProto(t, rightA, "memoh/ext/dup/v1/a.proto", "syntax = \"proto3\";\npackage memoh.ext.dup.v1;\n")
		writeTestProto(t, rightA, "memoh/ext/other/v1/b.proto", "syntax = \"proto3\";\npackage memoh.ext.dup.v1;\n")

		violations := CheckProtoRootCollisions([]string{leftA, leftB}, []string{rightA})
		if len(violations) != 3 {
			t.Fatalf("expected 3 within-side collision violations, got %d: %v", len(violations), violations)
		}
		for _, v := range violations {
			if v.Rule != ruleProtoRootCollision {
				t.Errorf("got rule %q, want %q (%v)", v.Rule, ruleProtoRootCollision, v)
			}
		}
	})

	t.Run("reports_violation_for_missing_proto_root", func(t *testing.T) {
		t.Parallel()

		leftRoot := t.TempDir()
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		violations := CheckProtoRootCollisions([]string{leftRoot}, []string{missing})
		if len(violations) != 1 || violations[0].Rule != ruleProtoRootCollision {
			t.Fatalf("expected 1 %s violation for missing root, got %v", ruleProtoRootCollision, violations)
		}
	})
}
