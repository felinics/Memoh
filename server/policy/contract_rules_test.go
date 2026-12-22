package policy

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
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

type testPackageImporter struct {
	pkgs     map[string]*types.Package
	fallback types.Importer
}

func (m testPackageImporter) Import(pkgPath string) (*types.Package, error) {
	if pkg, ok := m.pkgs[pkgPath]; ok {
		return pkg, nil
	}
	return m.fallback.Import(pkgPath)
}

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
				{
					Name: "PassiveAccountPoll",
					Auth: &commonv1.MethodAuthRule{
						Auth:               commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						Scope:              commonv1.AuthScope_AUTH_SCOPE_ACCOUNT,
						AllowMachine:       true,
						Permission:         "notifications:inbox:read",
						SkipSessionRenewal: true,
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
					Name: "StaffLogout",
					Auth: &commonv1.MethodAuthRule{
						Auth:               commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
						SkipSessionRenewal: true,
					},
				},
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
			name:    "rejects_customer_public_with_skip_session_renewal",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
			methods: []rpckittest.MethodSpec{
				{Name: "BadPublicSkip", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, SkipSessionRenewal: true}},
			},
		},
		{
			name:    "rejects_staff_public_with_skip_session_renewal",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_STAFF},
			methods: []rpckittest.MethodSpec{
				{Name: "BadStaffPublicSkip", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC, SkipSessionRenewal: true}},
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
			name:    "rejects_internal_with_skip_session_renewal",
			svcRule: &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_INTERNAL},
			methods: []rpckittest.MethodSpec{
				{Name: "BadInternalSkip", Auth: &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, SkipSessionRenewal: true}},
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

func buildSyntheticStoreDeps(t *testing.T) testPackageImporter {
	t.Helper()

	imp := testPackageImporter{
		pkgs:     make(map[string]*types.Package),
		fallback: importer.Default(),
	}
	compile := func(pkgPath, src string) {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "file.go", src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", pkgPath, err)
		}
		pkg, err := (&types.Config{Importer: imp}).Check(pkgPath, fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatalf("typecheck %s: %v", pkgPath, err)
		}
		imp.pkgs[pkgPath] = pkg
	}

	compile("github.com/jackc/pgx/v5", `package pgx
type Tx interface{ Commit() error }
type Row interface{ Scan(...any) error }
type Rows interface{ Next() bool }
type Batch struct{}
`)
	compile("github.com/jackc/pgx/v5/pgxpool", `package pgxpool
type Pool struct{}
`)
	compile("github.com/jackc/pgx/v5/pgconn", `package pgconn
type CommandTag struct{}
type PgError struct{ Code string }
`)
	compile("github.com/jackc/pgconn", `package pgconn
type CommandTag struct{}
`)
	compile("github.com/jackc/pgx/v5/pgtype", `package pgtype
type Text struct{ String string; Valid bool }
type Timestamptz struct{ Valid bool }
`)
	compile("github.com/jackc/pgtype", `package pgtype
type Numeric struct{ Int int64 }
`)
	compile(rawImportPath, `package raw
type DBTX interface{ Exec() error }
type Tx struct{}
type Reader interface{ seal() }
`)
	compile(dbImportPath, `package db
import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)
type Tx = raw.Tx
type Reader = raw.Reader
type Pool struct{}
func (p *Pool) RawPool() *pgxpool.Pool { return nil }
`)
	compile(modulePath+"/server/domains/demo/internal/store/sqlcgen", `package sqlcgen
type Queries struct{}
type User struct{ ID string }
type DBTX interface{ Exec() error }
`)
	compile(modulePath+"/server/domains/demo/public", `package public
type User struct{ ID string }
`)
	compile(modulePath+"/server/domains/demo/internal/domain", `package domain
import "github.com/jackc/pgx/v5/pgtype"
type User struct{ ID string }
type LeakyEnvelope struct{ Raw pgtype.Text }
`)
	return imp
}

func typecheckStoreFixture(t *testing.T, imp testPackageImporter, src string) *types.Package {
	t.Helper()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "store.go", src, 0)
	if err != nil {
		t.Fatalf("parse store fixture: %v", err)
	}
	pkg, err := (&types.Config{Importer: imp}).Check(modulePath+"/server/domains/demo/internal/store", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("typecheck store fixture: %v", err)
	}
	return pkg
}

func TestStoreImportPathAndForbiddenPackageMatchers(t *testing.T) {
	t.Parallel()

	if !isDomainStoreImportPath(modulePath+"/server/domains/iam/internal/store", modulePath) {
		t.Fatal("expected exact domain internal/store path to match")
	}
	if isDomainStoreImportPath(modulePath+"/server/domains/iam/internal/store/sqlcgen", modulePath) {
		t.Fatal("did not expect sqlcgen subpackage to match domain store target")
	}
	if isDomainStoreImportPath(modulePath+"/server/domains/iam/internal/service", modulePath) {
		t.Fatal("did not expect internal/service to match domain store target")
	}

	for _, forbidden := range []string{
		"github.com/jackc/pgx/v5",
		"github.com/jackc/pgx/v5/pgxpool",
		"github.com/jackc/pgx/v5/pgconn",
		"github.com/jackc/pgx/v5/pgtype",
		"github.com/jackc/pgconn",
		"github.com/jackc/pgconn/v2",
		"github.com/jackc/pgtype",
		"github.com/jackc/pgtype/ext",
		rawImportPath,
		"github.com/example/host/server/kernel/db/raw",
		modulePath + "/server/domains/iam/internal/store/sqlcgen",
		"github.com/example/host/server/domains/orders/internal/store/sqlcgen/sub",
	} {
		if !isForbiddenStoreAPIPackage(forbidden) {
			t.Errorf("expected %q to be forbidden in store exported API", forbidden)
		}
	}

	for _, allowed := range []string{
		"context",
		"time",
		dbImportPath,
		modulePath + "/server/domains/iam/internal/domain",
		modulePath + "/server/domains/iam/public",
		modulePath + "/server/kernel/pagination",
	} {
		if isForbiddenStoreAPIPackage(allowed) {
			t.Errorf("expected %q to be allowed in store exported API", allowed)
		}
	}
}

func TestFindStoreAPILeaks(t *testing.T) {
	t.Parallel()

	imp := buildSyntheticStoreDeps(t)

	t.Run("allows_clean_store_using_db_facade_and_private_driver_fields", func(t *testing.T) {
		t.Parallel()

		pkg := typecheckStoreFixture(t, imp, `package store
import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/domains/demo/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/demo/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/demo/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

type privateBase struct {
	tag pgconn.CommandTag
}

type hiddenInternal struct {
	Raw pgtype.Text
}

type StoreTx = db.Tx

type Store struct {
	privateBase
	q    *sqlcgen.Queries
	pool *pgxpool.Pool
	tx   pgx.Tx
}

type Page struct {
	Items []public.User
}

func New(pool *db.Pool) *Store {
	_ = hiddenInternal{}
	return &Store{}
}

func (s *Store) GetUser(ctx context.Context, r db.Reader, id string) (domain.User, error) {
	return domain.User{ID: id}, nil
}

func (s *Store) SaveUser(ctx context.Context, tx StoreTx, user public.User) (Page, error) {
	return Page{Items: []public.User{user}}, nil
}

func CleanAnonEmbed() struct{ privateBase } {
	return struct{ privateBase }{}
}

func (s *Store) privateHelper(dbtx raw.DBTX, row sqlcgen.User) pgtype.Text {
	return pgtype.Text{String: row.ID, Valid: true}
}
`)
		if violations := FindStoreAPILeaks(pkg); len(violations) != 0 {
			t.Fatalf("expected 0 store API leak violations, got %v", violations)
		}
	})

	t.Run("rejects_direct_param_return_and_var_leaks", func(t *testing.T) {
		t.Parallel()

		pkg := typecheckStoreFixture(t, imp, `package store
import (
	legacyconn "github.com/jackc/pgconn"
	legacytype "github.com/jackc/pgtype"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/domains/demo/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var DefaultBatch *pgx.Batch

type Store struct{}

func (s *Store) DirectPgx(tx pgx.Tx) pgx.Row { return nil }
func (s *Store) DirectPool() *pgxpool.Pool { return nil }
func (s *Store) DirectPgconn(tag pgconn.CommandTag) legacyconn.CommandTag { return legacyconn.CommandTag{} }
func (s *Store) DirectPgtype(v pgtype.Text) legacytype.Numeric { return legacytype.Numeric{} }
func (s *Store) DirectRaw(q raw.DBTX) raw.Tx { return raw.Tx{} }
func LoadRawUser() sqlcgen.User { return sqlcgen.User{} }
`)
		violations := FindStoreAPILeaks(pkg)
		for _, wantSubstr := range []string{
			"var DefaultBatch",
			"github.com/jackc/pgx/v5.Tx",
			"github.com/jackc/pgx/v5.Row",
			"github.com/jackc/pgx/v5/pgxpool.Pool",
			"github.com/jackc/pgx/v5/pgconn.CommandTag",
			"github.com/jackc/pgconn.CommandTag",
			"github.com/jackc/pgx/v5/pgtype.Text",
			"github.com/jackc/pgtype.Numeric",
			rawImportPath + ".DBTX",
			rawImportPath + ".Tx",
			"sqlcgen.User",
		} {
			if !slices.ContainsFunc(violations, func(v Violation) bool {
				return v.Rule == ruleStoreAPILeak && strings.Contains(v.Message, wantSubstr)
			}) {
				t.Errorf("expected %s violation mentioning %q, got %v", ruleStoreAPILeak, wantSubstr, violations)
			}
		}
	})

	t.Run("rejects_aliases_defined_collections_generics_and_direct_fields", func(t *testing.T) {
		t.Parallel()

		pkg := typecheckStoreFixture(t, imp, `package store
import (
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/v2/server/domains/demo/internal/store/sqlcgen"
)

type UserAlias = sqlcgen.User
type UserRows []sqlcgen.User
type RowHandler func(pgx.Row) error
type TextMap map[string]*pgtype.Text
type Box[T any] struct{ Value T }
type Constrained[T pgx.Rows] struct{}

type RowDTO struct {
	CreatedAt pgtype.Timestamptz
}

type EmbeddedRow struct {
	sqlcgen.User
}

type EmbeddedText struct {
	*pgtype.Text
}

func BadGeneric() Box[pgtype.Text] { return Box[pgtype.Text]{} }
func BadGenericFuncConstraint[T pgx.Rows]() error { return nil }
`)
		violations := FindStoreAPILeaks(pkg)
		for _, wantLabel := range []string{
			"type UserAlias",
			"type UserRows",
			"type RowHandler",
			"type TextMap",
			"type Constrained[T]",
			"field RowDTO.CreatedAt",
			"field EmbeddedRow.User",
			"field EmbeddedText.Text",
			"func BadGeneric",
			"func BadGenericFuncConstraint",
		} {
			if !slices.ContainsFunc(violations, func(v Violation) bool {
				return v.Rule == ruleStoreAPILeak && strings.Contains(v.Message, wantLabel)
			}) {
				t.Errorf("expected %s violation for %q, got %v", ruleStoreAPILeak, wantLabel, violations)
			}
		}
	})

	t.Run("rejects_transitive_embedded_unexported_alias_external_and_cyclic_leaks", func(t *testing.T) {
		t.Parallel()

		pkg := typecheckStoreFixture(t, imp, `package store
import (
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/v2/server/domains/demo/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/demo/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

type deepHidden struct {
	Raw pgtype.Text
}
type midHidden struct {
	deepHidden
}
type OuterEmbedded struct {
	midHidden
}

type hiddenWithMethod struct{}
func (hiddenWithMethod) RawRows() pgx.Rows { return nil }
type OuterPromotedMethod struct {
	hiddenWithMethod
}

type hiddenRow struct {
	Row sqlcgen.User
}
type OuterFieldToHidden struct {
	Data *hiddenRow
}
func GetHiddenRow() *hiddenRow { return nil }

type hiddenAlias = pgtype.Text
func GetHiddenAlias() hiddenAlias { return pgtype.Text{} }

type hiddenHandle struct{}
func (*hiddenHandle) Tag() pgconn.CommandTag { return pgconn.CommandTag{} }
func GetHiddenHandle() *hiddenHandle { return nil }

type cyclicHidden struct {
	Self *cyclicHidden
	Raw  pgtype.Text
}
type CyclicOuter struct {
	Next *CyclicOuter
	Data *cyclicHidden
}

type BadInterface interface {
	Raw() raw.DBTX
}

type hiddenIface interface {
	Raw() pgx.Rows
}

type hiddenRowAlias = sqlcgen.User

type EmbeddedHiddenAlias struct {
	hiddenRowAlias
}

type EmbeddedHiddenAliasPtr struct {
	*hiddenRowAlias
}

type midHiddenAlias struct {
	hiddenRowAlias
}

type OuterNestedHiddenAlias struct {
	midHiddenAlias
}

type WrapperAnonMethod struct {
	Inline struct{ hiddenWithMethod }
}

type WrapperAnonIface struct {
	Inline struct{ hiddenIface }
}

func LeakAnonMethod() struct{ hiddenWithMethod } { return struct{ hiddenWithMethod }{} }
func LeakAnonIface() struct{ hiddenIface }       { return struct{ hiddenIface }{} }
func LeakAnonAlias() struct{ hiddenRowAlias }    { return struct{ hiddenRowAlias }{} }

func GetExternalLeaky() domain.LeakyEnvelope { return domain.LeakyEnvelope{} }
`)
		violations := FindStoreAPILeaks(pkg)
		for _, wantLabel := range []string{
			"field OuterEmbedded.Raw",
			"method OuterPromotedMethod.RawRows",
			"field OuterFieldToHidden.Data",
			"func GetHiddenRow",
			"func GetHiddenAlias",
			"func GetHiddenHandle",
			"field CyclicOuter.Data",
			"method BadInterface.Raw",
			"embed EmbeddedHiddenAlias.hiddenRowAlias",
			"embed EmbeddedHiddenAliasPtr.hiddenRowAlias",
			"embed OuterNestedHiddenAlias.hiddenRowAlias",
			"field WrapperAnonMethod.Inline",
			"field WrapperAnonIface.Inline",
			"func LeakAnonMethod",
			"func LeakAnonIface",
			"func LeakAnonAlias",
			"func GetExternalLeaky",
		} {
			if !slices.ContainsFunc(violations, func(v Violation) bool {
				return v.Rule == ruleStoreAPILeak && strings.Contains(v.Message, wantLabel)
			}) {
				t.Errorf("expected %s violation for %q, got %v", ruleStoreAPILeak, wantLabel, violations)
			}
		}
	})
}

func TestCheckStoreAPIPurityEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("discovers_live_oss_domain_stores_without_sqlcgen", func(t *testing.T) {
		t.Parallel()

		_, targets, err := loadExportedPackages(t.Context(), "../..", false, func(pkgPath string) bool {
			return isDomainStoreImportPath(pkgPath, modulePath)
		})
		if err != nil {
			t.Fatalf("loadExportedPackages: %v", err)
		}
		for _, want := range []string{
			modulePath + "/server/domains/iam/internal/store",
			modulePath + "/server/domains/notifications/internal/store",
		} {
			if !slices.Contains(targets, want) {
				t.Errorf("expected live store target %q in %v", want, targets)
			}
		}
		if slices.ContainsFunc(targets, func(p string) bool { return strings.Contains(p, "sqlcgen") }) {
			t.Errorf("did not expect sqlcgen target in %v", targets)
		}
	})

	t.Run("catches_compiled_leaks_and_accepts_clean_store_module", func(t *testing.T) {
		t.Parallel()

		const mod = "example.com/storepurity"
		root := t.TempDir()
		writeFile := func(rel, content string) {
			t.Helper()
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}

		writeFile("go.mod", "module "+mod+"\n\ngo 1.24\n")
		writeFile("server/kernel/db/raw/raw.go", "package raw\ntype DBTX interface{ Exec() error }\n")
		writeFile("server/domains/demo/internal/store/sqlcgen/gen.go", "package sqlcgen\ntype Queries struct{}\ntype Row struct{ ID string }\n")
		writeFile("server/domains/demo/internal/store/store.go", `package store
import (
	"example.com/storepurity/server/domains/demo/internal/store/sqlcgen"
	"example.com/storepurity/server/kernel/db/raw"
)

type Store struct {
	q *sqlcgen.Queries
}

func New() *Store { return &Store{} }
func (s *Store) privateUse(q raw.DBTX) sqlcgen.Row { return sqlcgen.Row{} }
func (s *Store) GetID() string { return "" }
`)

		cleanViolations, err := CheckStoreAPIPurity(t.Context(), root, mod)
		if err != nil {
			t.Fatalf("CheckStoreAPIPurity clean: %v", err)
		}
		if len(cleanViolations) != 0 {
			t.Fatalf("expected 0 violations on clean store module, got %v", cleanViolations)
		}

		writeFile("server/domains/demo/internal/store/leak.go", `package store
import (
	"example.com/storepurity/server/domains/demo/internal/store/sqlcgen"
	"example.com/storepurity/server/kernel/db/raw"
)

type hidden struct {
	Row sqlcgen.Row
}

type LeakyResult struct {
	hidden
}

func (s *Store) LeakRaw(q raw.DBTX) LeakyResult { return LeakyResult{} }
`)

		leakyViolations, err := CheckStoreAPIPurity(t.Context(), root, mod)
		if err != nil {
			t.Fatalf("CheckStoreAPIPurity leaky: %v", err)
		}
		for _, wantSubstr := range []string{"field LeakyResult.Row", "method Store.LeakRaw"} {
			if !slices.ContainsFunc(leakyViolations, func(v Violation) bool {
				return v.Rule == ruleStoreAPILeak && strings.Contains(v.Message, wantSubstr)
			}) {
				t.Errorf("expected %s violation mentioning %q, got %v", ruleStoreAPILeak, wantSubstr, leakyViolations)
			}
		}
	})
}

func TestFindPackageTypeLeaksGenericFuncConstraint(t *testing.T) {
	t.Parallel()

	imp := testPackageImporter{
		pkgs:     make(map[string]*types.Package),
		fallback: importer.Default(),
	}
	fset := token.NewFileSet()
	src := `package public
type hiddenConstraint interface { ~string }
func BadGenericFunc[T hiddenConstraint]() error { return nil }
`
	file, err := parser.ParseFile(fset, "public.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	pkg, err := (&types.Config{Importer: imp}).Check(modulePath+"/server/domains/demo/public", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("typecheck fixture: %v", err)
	}
	violations := FindPackageTypeLeaks(pkg)
	if !slices.ContainsFunc(violations, func(v Violation) bool {
		return v.Rule == ruleExportedAPILeak && strings.Contains(v.Message, "func BadGenericFunc")
	}) {
		t.Fatalf("expected %s violation for generic function type parameter constraint, got %v", ruleExportedAPILeak, violations)
	}
}
