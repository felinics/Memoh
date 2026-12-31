package iam_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func devTestConfig() iam.Config {
	cfg := iam.DefaultConfig()
	cfg.OTPPepper = config.NewSecret("dev-iam-otp-pepper-change-me")
	cfg.TOTPEncryptionKey = config.NewSecret("dev-only-totp-encryption-key-32bytes!")
	return cfg
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	// DefaultConfig ships empty secrets: OTPPepper is optional without an outbound mailer,
	// while EmailOTPEnabled=true or non-dev validation still requires explicit secrets.
	if err := iam.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() without email OTP failed: %v", err)
	}
	if err := iam.DefaultConfig().ValidateWithOptions(iam.ValidateOptions{IsDev: true, EmailOTPEnabled: true}); err == nil {
		t.Fatal("expected ValidateWithOptions(EmailOTPEnabled=true) to reject empty OTPPepper")
	}
	if err := iam.DefaultConfig().ValidateEnv(false); err == nil {
		t.Fatal("expected DefaultConfig().ValidateEnv(false) to reject empty TOTPEncryptionKey")
	}

	cfg := devTestConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("devTestConfig().Validate() failed: %v", err)
	}

	badCookie := cfg
	badCookie.SessionCookieName = " "
	if err := badCookie.Validate(); err == nil {
		t.Fatalf("expected empty SessionCookieName to fail validation")
	}

	badTTL := cfg
	badTTL.SessionIdleTTLHours = -1
	if err := badTTL.Validate(); err == nil {
		t.Fatalf("expected negative SessionIdleTTLHours to fail validation")
	}

	// MaxTenantsPerUser == 0 means unlimited (valid); positive values are rejected in single_tenant and allowed in multi_tenant.
	unlimited := cfg
	unlimited.MaxTenantsPerUser = 0
	if err := unlimited.Validate(); err != nil {
		t.Fatalf("expected MaxTenantsPerUser=0 (unlimited) to succeed: %v", err)
	}
	singleWithMax := cfg
	singleWithMax.Tenancy.Mode = public.TenancyModeSingle
	singleWithMax.MaxTenantsPerUser = 1
	if err := singleWithMax.Validate(); err == nil {
		t.Fatal("expected MaxTenantsPerUser > 0 in single_tenant mode to fail validation")
	}
	multiWithMax := cfg
	multiWithMax.Tenancy.Mode = public.TenancyModeMulti
	multiWithMax.MaxTenantsPerUser = 3
	if err := multiWithMax.Validate(); err != nil {
		t.Fatalf("expected MaxTenantsPerUser > 0 in multi_tenant mode to succeed: %v", err)
	}
	negMax := cfg
	negMax.MaxTenantsPerUser = -1
	if err := negMax.Validate(); err == nil {
		t.Fatalf("expected negative MaxTenantsPerUser to fail validation")
	}

	// DefaultTenantName and DefaultPersonalTenantName reject control characters, oversized values, and invalid UTF-8.
	for _, badName := range []string{strings.Repeat("x", 256), "Bad\nTeam", "Bad\xffTeam"} {
		badSingle := cfg
		badSingle.Tenancy.Mode = public.TenancyModeSingle
		badSingle.Tenancy.SingleTenant.DefaultTenantName = badName
		if err := badSingle.Validate(); err == nil || !strings.Contains(err.Error(), "UTF-8 bytes") {
			t.Errorf("expected invalid SingleTenant.DefaultTenantName %q to fail with UTF-8 bytes message, got %v", badName, err)
		}

		badPersonal := cfg
		badPersonal.DefaultPersonalTenantName = badName
		if err := badPersonal.Validate(); err == nil || !strings.Contains(err.Error(), "UTF-8 bytes") {
			t.Errorf("expected invalid DefaultPersonalTenantName %q to fail with UTF-8 bytes message, got %v", badName, err)
		}
	}

	// Open-set credential environment accepts lowercase identifier and rejects invalid syntax.
	customEnv := cfg
	customEnv.CredentialEnvironment = "staging"
	if err := customEnv.Validate(); err != nil {
		t.Fatalf("expected valid open-set CredentialEnvironment to succeed: %v", err)
	}
	badEnv := cfg
	badEnv.CredentialEnvironment = "INVALID!"
	if err := badEnv.Validate(); err == nil {
		t.Fatalf("expected invalid CredentialEnvironment to fail validation")
	}

	// Explicit 0 PATRotationGraceMinutes is preserved and valid; negative fails.
	zeroGrace := cfg
	zeroGrace.PATRotationGraceMinutes = new(0)
	if err := zeroGrace.Validate(); err != nil {
		t.Fatalf("expected PATRotationGraceMinutes=0 to succeed: %v", err)
	}
	negGrace := cfg
	negGrace.PATRotationGraceMinutes = new(-1)
	if err := negGrace.Validate(); err == nil {
		t.Fatalf("expected negative PATRotationGraceMinutes to fail validation")
	}

	shortPepper := cfg
	shortPepper.OTPPepper = config.NewSecret("too-short")
	if err := shortPepper.Validate(); err == nil {
		t.Fatalf("expected short OTPPepper to fail validation")
	}

	shortTOTP := cfg
	shortTOTP.TOTPEncryptionKey = config.NewSecret("too-short-totp-key")
	if err := shortTOTP.Validate(); err == nil {
		t.Fatalf("expected short TOTPEncryptionKey to fail validation")
	}

	// TOTPKeyID and PreviousTOTPKeys rotation validation.
	rotatedTOTP := cfg
	rotatedTOTP.TOTPKeyID = "v2"
	rotatedTOTP.PreviousTOTPKeys = map[string]config.Secret{
		"v1": config.NewSecret(strings.Repeat("a", 32)),
	}
	if err := rotatedTOTP.Validate(); err != nil {
		t.Fatalf("expected valid rotated PreviousTOTPKeys to pass validation: %v", err)
	}
	for name, mutate := range map[string]func(*iam.Config){
		"empty_previous_kid": func(c *iam.Config) {
			c.PreviousTOTPKeys = map[string]config.Secret{" ": config.NewSecret(strings.Repeat("a", 32))}
		},
		"reuse_active_kid": func(c *iam.Config) {
			c.TOTPKeyID = "v2"
			c.PreviousTOTPKeys = map[string]config.Secret{"v2": config.NewSecret(strings.Repeat("a", 32))}
		},
		"reuse_default_v1_kid": func(c *iam.Config) {
			c.TOTPKeyID = ""
			c.PreviousTOTPKeys = map[string]config.Secret{"v1": config.NewSecret(strings.Repeat("a", 32))}
		},
		"short_previous_secret": func(c *iam.Config) {
			c.TOTPKeyID = "v2"
			c.PreviousTOTPKeys = map[string]config.Secret{"v1": config.NewSecret("too-short")}
		},
		"previous_without_primary": func(c *iam.Config) {
			c.TOTPEncryptionKey = config.Secret{}
			c.TOTPKeyID = "v2"
			c.PreviousTOTPKeys = map[string]config.Secret{"v1": config.NewSecret(strings.Repeat("a", 32))}
		},
		"duplicate_trimmed_kid": func(c *iam.Config) {
			c.TOTPKeyID = "v2"
			prev := map[string]config.Secret{
				"v1": config.NewSecret(strings.Repeat("a", 32)),
			}
			prev[" "+strings.TrimSpace("v1")+" "] = config.NewSecret(strings.Repeat("b", 32))
			c.PreviousTOTPKeys = prev
		},
	} {
		bad := cfg
		mutate(&bad)
		if err := bad.Validate(); err == nil {
			t.Errorf("TOTP rotation case %s: expected validation error, got nil", name)
		}
	}

	// Loopback URLs (including *.localhost and 127.0.0.0/8) remain allowed over HTTP via kernel httpclient helpers.
	loopbackCfg := cfg
	loopbackCfg.PublicBaseURL = "http://api.localhost:18080"
	loopbackCfg.FrontendBaseURL = "http://127.0.0.2:3000"
	if err := loopbackCfg.Validate(); err != nil {
		t.Fatalf("expected loopback HTTP base URLs to validate: %v", err)
	}

	badRoute := cfg
	badRoute.Routes.LoginPath = "https://evil.example/login"
	if err := badRoute.Validate(); err == nil {
		t.Fatalf("expected absolute URL route to fail validation")
	}

	// Customer OIDC provider validates custom authorize origins and signing algorithms.
	customOIDC := cfg
	customOIDC.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:                 true,
		DisplayName:             "  Authelia  ",
		IssuerURL:               "https://idp.example.com/oauth2/default",
		ClientID:                "memoh-customer",
		ClientSecret:            config.NewSecret("super-secret-client-value"),
		AllowedAuthorizeOrigins: []string{"https://login.example.com"},
		AllowedSigningAlgs:      []string{"RS384", "ES384"},
	}
	if err := customOIDC.Validate(); err != nil {
		t.Fatalf("expected customer OIDC with custom display_name, authorize origin, and signing algs to validate: %v", err)
	}

	// Customer OIDC display_name permits empty/whitespace-only and up to 64 Unicode runes after trimming.
	for _, validDisplayName := range []string{
		"",
		"   ",
		"Acme SSO",
		"  " + strings.Repeat("e", 64) + "  ",
		strings.Repeat("\u00e9", 64),
	} {
		okName := customOIDC
		okName.OAuth.OIDC.DisplayName = validDisplayName
		if err := okName.Validate(); err != nil {
			t.Errorf("expected customer OIDC display_name %q to pass validation: %v", validDisplayName, err)
		}
	}

	// Customer OIDC display_name rejects >64 runes and control characters.
	for _, invalidDisplayName := range []string{
		strings.Repeat("a", 65),
		strings.Repeat("\u00e9", 65),
		"Auth\nelia",
		"Auth\relia",
		"Auth\telia",
		"Auth\x00elia",
		"Auth\x7felia",
	} {
		badName := customOIDC
		badName.OAuth.OIDC.DisplayName = invalidDisplayName
		if err := badName.Validate(); err == nil {
			t.Errorf("expected customer OIDC display_name %q to fail validation", invalidDisplayName)
		}
	}

	badOrigin := customOIDC
	badOrigin.OAuth.OIDC.AllowedAuthorizeOrigins = []string{"http://insecure.example.com"}
	if err := badOrigin.Validate(); err == nil {
		t.Fatalf("expected non-HTTPS allowed_authorize_origins outside loopback to fail validation")
	}

	for _, badAlg := range []string{"none", "HS256", ""} {
		badAlgs := customOIDC
		badAlgs.OAuth.OIDC.AllowedSigningAlgs = []string{badAlg}
		if err := badAlgs.Validate(); err == nil {
			t.Errorf("expected disallowed OIDC signing algorithm %q to fail validation", badAlg)
		}
	}

	// Malformed Apple PrivateKeyPEM MUST be rejected by Config.Validate().
	badApple := cfg
	badApple.OAuth.Apple = iam.AppleOAuthConfig{
		Enabled:       true,
		IssuerURL:     "https://appleid.apple.com",
		ClientID:      "com.memoh.web",
		TeamID:        "TEAM123456",
		KeyID:         "KEY1234567",
		PrivateKeyPEM: config.NewSecret("not-a-valid-pem-private-key"),
	}
	if err := badApple.Validate(); err == nil {
		t.Fatal("expected malformed Apple private_key_pem to fail Config.Validate()")
	}
}

func TestConfigValidateEnv(t *testing.T) {
	t.Parallel()

	cfg := devTestConfig()
	if err := cfg.ValidateEnv(true); err != nil {
		t.Fatalf("ValidateEnv(isDev=true) failed on explicit dev secrets: %v", err)
	}

	// Non-dev allows empty OTPPepper when EmailOTPEnabled=false, but rejects dev/placeholder OTPPepper when set.
	noPepperProd := cfg
	noPepperProd.OTPPepper = config.Secret{}
	noPepperProd.TOTPEncryptionKey = config.NewSecret(strings.Repeat("k", 32))
	if err := noPepperProd.ValidateEnv(false); err != nil {
		t.Fatalf("ValidateEnv(isDev=false) unexpectedly rejected empty OTPPepper when email OTP is off: %v", err)
	}
	if err := noPepperProd.ValidateWithOptions(iam.ValidateOptions{IsDev: false, EmailOTPEnabled: true}); err == nil {
		t.Fatal("ValidateWithOptions(IsDev=false, EmailOTPEnabled=true) unexpectedly accepted empty OTPPepper")
	}

	// Non-dev must reject dev-prefixed, change-me, and placeholder OTPPepper values whenever supplied.
	for _, weak := range []string{
		"dev-iam-otp-pepper-1234567890",
		"prod-otp-change-me-1234567890",
		"my-placeholder-secret-123456",
	} {
		bad := cfg
		bad.OTPPepper = config.NewSecret(weak)
		bad.TOTPEncryptionKey = config.NewSecret(strings.Repeat("k", 32))
		if err := bad.ValidateEnv(false); err == nil {
			t.Errorf("ValidateEnv(isDev=false) unexpectedly accepted OTPPepper %q", weak)
		}
	}

	// Non-dev must reject empty, dev-prefixed, change-me, and placeholder TOTPEncryptionKey values.
	for _, weak := range []string{
		"",
		"dev-only-totp-encryption-key-32bytes!",
		"totp-key-with-change-me-32bytes!!",
		"totp-key-with-placeholder-32bytes",
	} {
		bad := cfg
		bad.OTPPepper = config.NewSecret(strings.Repeat("p", 32))
		bad.TOTPEncryptionKey = config.NewSecret(weak)
		if err := bad.ValidateEnv(false); err == nil {
			t.Errorf("ValidateEnv(isDev=false) unexpectedly accepted TOTPEncryptionKey %q", weak)
		}
	}

	// Non-dev must also reject weak/dev secrets in PreviousTOTPKeys.
	weakPrev := cfg
	weakPrev.OTPPepper = config.NewSecret(strings.Repeat("p", 32))
	weakPrev.TOTPEncryptionKey = config.NewSecret(strings.Repeat("k", 32))
	weakPrev.TOTPKeyID = "v2"
	weakPrev.PreviousTOTPKeys = map[string]config.Secret{
		"v1": config.NewSecret("dev-only-totp-encryption-key-32bytes!"),
	}
	if err := weakPrev.ValidateEnv(false); err == nil {
		t.Fatal("ValidateEnv(isDev=false) unexpectedly accepted weak PreviousTOTPKeys value")
	}

	// Non-dev passes when primary and previous secrets use strong non-dev entropy.
	prod := cfg
	prod.OTPPepper = config.NewSecret(strings.Repeat("p", 32))
	prod.TOTPEncryptionKey = config.NewSecret(strings.Repeat("k", 32))
	prod.TOTPKeyID = "v2"
	prod.PreviousTOTPKeys = map[string]config.Secret{
		"v1": config.NewSecret(strings.Repeat("r", 32)),
	}
	if err := prod.ValidateEnv(false); err != nil {
		t.Fatalf("ValidateEnv(isDev=false) failed with custom secrets: %v", err)
	}
}

func TestCustomerConfigDefaultsAndDocTags(t *testing.T) {
	t.Parallel()
	cfg := iam.DefaultConfig()
	if cfg.Tenancy.Mode != public.TenancyModeSingle ||
		cfg.Tenancy.SingleTenant.DefaultTenantName != "Memoh" ||
		cfg.Tenancy.SingleTenant.DefaultTenantSlug != "default" ||
		cfg.DefaultPersonalTenantName != "Personal Team" ||
		!cfg.LocalPassword.Enabled || cfg.LocalPassword.MinLength != 12 || cfg.LocalPassword.MaxLength != 128 ||
		cfg.Admission.OpenSignup || !cfg.Admission.AllowTenantInviteSignup ||
		cfg.OTPTTLMinutes != 10 || cfg.OTPMaxAttempts != 5 ||
		cfg.DefaultPATExpiryDays != 90 || cfg.MaxPATExpiryDays != 365 || cfg.TenantDeleteGraceDays != 7 ||
		cfg.MaxTenantsPerUser != 0 || cfg.CredentialEnvironment != public.EnvLive ||
		cfg.PATRotationGraceMinutes == nil || *cfg.PATRotationGraceMinutes != 5 ||
		cfg.WebAuthn.Enabled() || cfg.WebAuthn.RPID != "" || cfg.WebAuthn.RPDisplayName != "" || len(cfg.WebAuthn.RPOrigins) != 0 ||
		cfg.WebAuthn.AllowLegacyES256 == nil || !*cfg.WebAuthn.AllowLegacyES256 ||
		cfg.OAuth.OIDC.SkipLocalMFA ||
		cfg.TOTPKeyID != "v1" ||
		!cfg.OTPPepper.IsEmpty() || !cfg.TOTPEncryptionKey.IsEmpty() {
		t.Fatalf("unexpected IAM customer defaults: %+v", cfg)
	}
	cfgType := reflect.TypeFor[iam.Config]()
	for _, fieldName := range []string{"Tenancy", "PrimaryAuthMethod", "Admission", "LocalPassword", "DefaultPersonalTenantName", "TOTPEncryptionKey", "TOTPKeyID", "PreviousTOTPKeys"} {
		field, ok := cfgType.FieldByName(fieldName)
		if !ok || field.Tag.Get("doc") == "" {
			t.Errorf("Config.%s is missing doc struct tag", fieldName)
		}
	}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[iam.TenancyConfig](),
		reflect.TypeFor[iam.SingleTenantConfig](),
		reflect.TypeFor[iam.AdmissionConfig](),
		reflect.TypeFor[iam.LocalPasswordConfig](),
		reflect.TypeFor[iam.GoogleOAuthConfig](),
		reflect.TypeFor[iam.CustomerOIDCConfig](),
		reflect.TypeFor[iam.RoutesConfig](),
		reflect.TypeFor[iam.WebAuthnConfig](),
	} {
		for field := range typ.Fields() {
			if field.Tag.Get("doc") == "" {
				t.Errorf("%s.%s is missing doc struct tag", typ.Name(), field.Name)
			}
		}
	}
}

func TestConfigValidateWithOptionsOrthogonalFlags(t *testing.T) {
	t.Parallel()

	prodSecret := config.NewSecret(strings.Repeat("k", 32))

	// 1. AllowPrivateHTTP permits private LAN HTTP URLs for self-hosted deployments while still rejecting public HTTP.
	lanCfg := iam.DefaultConfig()
	lanCfg.TOTPEncryptionKey = prodSecret
	lanCfg.PublicBaseURL = "http://192.168.1.50:18080"
	lanCfg.FrontendBaseURL = "http://192.168.1.50:3000"
	lanCfg.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		IssuerURL:    "http://192.168.1.10:8080/realms/home",
		ClientID:     "memoh",
		ClientSecret: config.NewSecret("oidc-client-secret"),
		Scopes:       []string{"openid", "email", "profile"},
	}
	if err := lanCfg.ValidateWithOptions(iam.ValidateOptions{
		IsDev:            false,
		AllowPrivateHTTP: false,
	}); err == nil {
		t.Fatal("expected private LAN HTTP URLs to fail when AllowPrivateHTTP=false")
	}
	if err := lanCfg.ValidateWithOptions(iam.ValidateOptions{
		IsDev:            false,
		AllowPrivateHTTP: true,
	}); err != nil {
		t.Fatalf("expected private LAN HTTP URLs to succeed when AllowPrivateHTTP=true: %v", err)
	}
	badSchemeCfg := lanCfg
	badSchemeCfg.PublicBaseURL = "ftp://192.168.1.50:18080"
	if err := badSchemeCfg.ValidateWithOptions(iam.ValidateOptions{
		IsDev:            false,
		AllowPrivateHTTP: true,
	}); err == nil {
		t.Fatal("expected non-HTTP(S) scheme URL to fail even when AllowPrivateHTTP=true")
	}

	// 3. LocalPassword length bounds and primary auth fail-fast invariant (Passkey-only cannot register user #1).
	weakMin := iam.DefaultConfig()
	weakMin.LocalPassword.MinLength = 7
	if err := weakMin.Validate(); err == nil {
		t.Fatal("expected local_password.min_length < 8 to fail validation")
	}
	invertedBounds := iam.DefaultConfig()
	invertedBounds.LocalPassword.MinLength = 32
	invertedBounds.LocalPassword.MaxLength = 16
	if err := invertedBounds.Validate(); err == nil {
		t.Fatal("expected local_password.max_length < min_length to fail validation")
	}

	passkeyOnly := iam.DefaultConfig()
	passkeyOnly.LocalPassword.Enabled = false
	passkeyOnly.WebAuthn = iam.WebAuthnConfig{
		RPID:          "localhost",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"http://localhost:3000"},
	}
	if err := passkeyOnly.ValidateWithOptions(iam.ValidateOptions{
		IsDev:                    true,
		EmailOTPEnabled:          false,
		RequirePrimaryAuthMethod: true,
	}); err == nil {
		t.Fatal("expected passkey-only config with no email_otp/password/OAuth to fail primary auth invariant")
	}
	if err := passkeyOnly.ValidateWithOptions(iam.ValidateOptions{
		IsDev:                    true,
		EmailOTPEnabled:          true,
		RequirePrimaryAuthMethod: true,
	}); err == nil {
		t.Fatal("expected EmailOTPEnabled=true with empty OTPPepper to fail")
	}
	passkeyOnly.OTPPepper = config.NewSecret("dev-otp-pepper-1234567890")
	if err := passkeyOnly.ValidateWithOptions(iam.ValidateOptions{
		IsDev:                    true,
		EmailOTPEnabled:          true,
		RequirePrimaryAuthMethod: true,
	}); err != nil {
		t.Fatalf("expected EmailOTPEnabled=true with OTPPepper to satisfy primary auth invariant: %v", err)
	}

	// 4. Customer OIDC scope validation rejects whitespace scopes.
	badOIDCScopes := lanCfg
	badOIDCScopes.OAuth.OIDC.Scopes = []string{"openid", "bad scope"}
	if err := badOIDCScopes.ValidateWithOptions(iam.ValidateOptions{
		IsDev:            false,
		AllowPrivateHTTP: true,
	}); err == nil {
		t.Fatal("expected customer OIDC scope with whitespace to fail validation")
	}
}

func TestSignupConfigValidation(t *testing.T) {
	t.Parallel()

	base := iam.DefaultConfig()
	if base.Signup.RequireSignupConfirmation {
		t.Fatal("expected OSS default require_signup_confirmation=false")
	}
	if base.SignupTicketTTLMinutes != 15 || base.Routes.SignupCompletePath != "/signup/complete" {
		t.Fatalf("unexpected signup defaults: ttl=%d path=%q", base.SignupTicketTTLMinutes, base.Routes.SignupCompletePath)
	}

	// 1. Confirmation enabled with zero required legal documents is valid.
	confirmOnly := base
	confirmOnly.Signup.RequireSignupConfirmation = true
	if err := confirmOnly.Validate(); err != nil {
		t.Fatalf("confirm-only signup config should be valid: %v", err)
	}

	// 2. Legal documents configured while require_signup_confirmation=false fails closed.
	docsWithoutConfirm := base
	docsWithoutConfirm.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
	}
	if err := docsWithoutConfirm.Validate(); err == nil {
		t.Fatal("expected required_legal_documents with require_signup_confirmation=false to fail")
	}

	// 3. Valid HTTPS and relative legal document URLs succeed.
	validDocs := base
	validDocs.Signup.RequireSignupConfirmation = true
	validDocs.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
		{Type: "privacy_policy", Version: "2026-12-01", URL: "/legal/privacy"},
	}
	if err := validDocs.Validate(); err != nil {
		t.Fatalf("valid signup legal docs failed validation: %v", err)
	}
	if got := validDocs.Signup.LegalDocuments(); len(got) != 2 || got[0].Type != "terms_of_service" || got[1].URL != "/legal/privacy" {
		t.Fatalf("unexpected LegalDocuments() projection: %+v", got)
	}

	// 4. Reject duplicate types, bad type syntax, blank/control versions, unsafe URLs, and out-of-range TTL.
	invalidCases := []struct {
		name   string
		mutate func(*iam.Config)
		opts   iam.ValidateOptions
	}{
		{
			name: "duplicate_type",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "v1", URL: "https://example.com/tos-1"},
					{Type: "terms_of_service", Version: "v2", URL: "https://example.com/tos-2"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "invalid_type_regex",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "Terms-Of-Service", Version: "v1", URL: "https://example.com/tos"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "empty_version",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "   ", URL: "https://example.com/tos"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "javascript_url",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "v1", URL: "javascript:alert(1)"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "protocol_relative_url",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "v1", URL: "//evil.example/tos"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "public_http_url",
			mutate: func(c *iam.Config) {
				c.Signup.RequireSignupConfirmation = true
				c.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "v1", URL: "http://example.com/tos"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "ttl_exceeds_max",
			mutate: func(c *iam.Config) {
				c.SignupTicketTTLMinutes = 61
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "ttl_negative",
			mutate: func(c *iam.Config) {
				c.SignupTicketTTLMinutes = -5
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "invalid_signup_complete_path",
			mutate: func(c *iam.Config) {
				c.Routes.SignupCompletePath = "https://evil.example/signup/complete"
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := iam.DefaultConfig()
			tc.mutate(&cfg)
			if err := cfg.ValidateWithOptions(tc.opts); err == nil {
				t.Fatalf("expected validation error for case %s", tc.name)
			}
		})
	}

	// 5. Loopback HTTP and AllowPrivateHTTP private LAN URLs are permitted when configured.
	loopbackDoc := base
	loopbackDoc.Signup.RequireSignupConfirmation = true
	loopbackDoc.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
		{Type: "terms_of_service", Version: "v1", URL: "http://127.0.0.1:3000/terms"},
	}
	if err := loopbackDoc.Validate(); err != nil {
		t.Fatalf("loopback HTTP legal doc URL should pass: %v", err)
	}
	lanDoc := base
	lanDoc.Signup.RequireSignupConfirmation = true
	lanDoc.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
		{Type: "terms_of_service", Version: "v1", URL: "http://192.168.1.50:3000/terms"},
	}
	if err := lanDoc.ValidateWithOptions(iam.ValidateOptions{IsDev: true, AllowPrivateHTTP: false}); err == nil {
		t.Fatal("expected private LAN HTTP legal doc URL to fail when AllowPrivateHTTP=false")
	}
	if err := lanDoc.ValidateWithOptions(iam.ValidateOptions{IsDev: true, AllowPrivateHTTP: true}); err != nil {
		t.Fatalf("expected private LAN HTTP legal doc URL to pass when AllowPrivateHTTP=true: %v", err)
	}
}

func TestModernAuthConfigValidation(t *testing.T) {
	t.Parallel()

	// Valid configuration exercising PrimaryAuthMethod, DisplayOrder, Google One Tap, LoginMagicPath, and RelatedOrigins (5 unique eTLD+1 labels, 6 origins with duplicates).
	valid := iam.DefaultConfig()
	valid.PrimaryAuthMethod = "oauth_google"
	valid.Routes.LoginMagicPath = "/login/magic"
	valid.OAuth.DisplayOrder = []string{"google", "github", "oidc"}
	valid.OAuth.Google.Enabled = true
	valid.OAuth.Google.OneTapEnabled = true
	valid.OAuth.Google.ClientID = "google-cid"
	valid.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
	valid.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		IssuerURL:    "https://idp.example.com/oauth2/default",
		ClientID:     "oidc-cid",
		ClientSecret: config.NewSecret("oidc-secret"),
		SkipLocalMFA: true,
	}
	valid.WebAuthn = iam.WebAuthnConfig{
		RPID:          "example.com",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"https://app.example.com"},
		RelatedOrigins: []string{
			"https://alpha.one.com",
			"https://beta.one.co.uk", // Same registrable label "one" as one.com
			"https://alpha.one.com",  // Duplicate entry deduplicated cleanly
			"https://two.example",
			"https://three.example",
			"https://four.example",
			"https://five.example",
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid modern auth config to pass, got: %v", err)
	}

	invalidCases := []struct {
		name   string
		mutate func(*iam.Config)
		opts   iam.ValidateOptions
	}{
		{
			name: "invalid_primary_auth_method_uppercase",
			mutate: func(c *iam.Config) {
				c.PrimaryAuthMethod = "PASSWORD"
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "invalid_display_order_uppercase",
			mutate: func(c *iam.Config) {
				c.OAuth.DisplayOrder = []string{"Google"}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "duplicate_display_order",
			mutate: func(c *iam.Config) {
				c.OAuth.DisplayOrder = []string{"google", "github", "google"}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "one_tap_without_google_enabled",
			mutate: func(c *iam.Config) {
				c.OAuth.Google.Enabled = false
				c.OAuth.Google.OneTapEnabled = true
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "oidc_skip_local_mfa_without_oidc_enabled",
			mutate: func(c *iam.Config) {
				c.OAuth.OIDC.Enabled = false
				c.OAuth.OIDC.SkipLocalMFA = true
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "invalid_login_magic_path",
			mutate: func(c *iam.Config) {
				c.Routes.LoginMagicPath = "https://evil.example/login/magic"
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "related_origins_without_webauthn",
			mutate: func(c *iam.Config) {
				c.WebAuthn.RelatedOrigins = []string{"https://other.example"}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "related_origins_with_path",
			mutate: func(c *iam.Config) {
				c.WebAuthn = iam.WebAuthnConfig{
					RPID:           "example.com",
					RPDisplayName:  "Memoh",
					RPOrigins:      []string{"https://app.example.com"},
					RelatedOrigins: []string{"https://other.example/path"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "related_origins_non_https_public",
			mutate: func(c *iam.Config) {
				c.WebAuthn = iam.WebAuthnConfig{
					RPID:           "example.com",
					RPDisplayName:  "Memoh",
					RPOrigins:      []string{"https://app.example.com"},
					RelatedOrigins: []string{"http://other.example"},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
		{
			name: "related_origins_exceeds_5_unique_labels",
			mutate: func(c *iam.Config) {
				c.WebAuthn = iam.WebAuthnConfig{
					RPID:          "example.com",
					RPDisplayName: "Memoh",
					RPOrigins:     []string{"https://app.example.com"},
					RelatedOrigins: []string{
						"https://one.com",
						"https://two.com",
						"https://three.com",
						"https://four.com",
						"https://five.com",
						"https://six.com",
					},
				}
			},
			opts: iam.ValidateOptions{IsDev: true},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := iam.DefaultConfig()
			tc.mutate(&cfg)
			if err := cfg.ValidateWithOptions(tc.opts); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestConfigAvatarStorageValidation(t *testing.T) {
	t.Parallel()

	// Omitted avatar_storage (driver=none) is valid in both dev and prod.
	baseProd := devTestConfig()
	baseProd.PublicBaseURL = "https://api.memoh.example"
	baseProd.FrontendBaseURL = "https://app.memoh.example"
	baseProd.OTPPepper = config.NewSecret("nondev-otp-pepper-minimum-16-chars")
	baseProd.TOTPEncryptionKey = config.NewSecret("nondev-totp-key-minimum-32-chars")
	if baseProd.AvatarStorageConfigured() {
		t.Fatal("expected omitted avatar_storage to report AvatarStorageConfigured() == false")
	}
	if err := baseProd.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err != nil {
		t.Fatalf("prod config without avatar_storage failed: %v", err)
	}

	// Partial S3 settings without driver=s3 fail fast.
	partial := baseProd
	partial.AvatarStorage = storage.StoreConfig{
		S3: storage.S3StoreConfig{Bucket: "memoh-avatars"},
	}
	if !partial.AvatarStorageConfigured() {
		t.Fatal("expected partial avatar_storage to report AvatarStorageConfigured() == true")
	}
	if err := partial.ValidateWithOptions(iam.ValidateOptions{IsDev: true}); err == nil || !strings.Contains(err.Error(), "avatar_storage") {
		t.Fatalf("expected partial avatar_storage to fail fast, got %v", err)
	}

	// driver=none with public_base_url fails fast.
	noneWithCDN := baseProd
	noneWithCDN.AvatarStorage = storage.StoreConfig{
		Driver:        storage.DriverNone,
		PublicBaseURL: "https://avatars.memoh.example",
	}
	if err := noneWithCDN.ValidateWithOptions(iam.ValidateOptions{IsDev: true}); err == nil || !strings.Contains(err.Error(), "public_base_url") {
		t.Fatalf("expected driver=none with public_base_url to fail, got %v", err)
	}

	// Local driver passes in both dev and OSS prod, rejects missing dir, rejects S3 cross-driver fields, and enforces HTTPS public_base_url under strict TLS.
	localCfg := baseProd
	localCfg.AvatarStorage = storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: "/var/lib/memoh/avatars"},
	}
	if !localCfg.AvatarStorageConfigured() {
		t.Fatal("expected local avatar_storage to report AvatarStorageConfigured() == true")
	}
	if err := localCfg.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err != nil {
		t.Fatalf("valid local avatar_storage failed in OSS prod: %v", err)
	}
	localMissingDir := baseProd
	localMissingDir.AvatarStorage = storage.StoreConfig{Driver: storage.DriverLocal}
	if err := localMissingDir.ValidateWithOptions(iam.ValidateOptions{IsDev: true}); err == nil || !strings.Contains(err.Error(), "local.dir") {
		t.Fatalf("expected local avatar_storage without dir to fail, got %v", err)
	}
	localHTTPCDN := localCfg
	localHTTPCDN.AvatarStorage.PublicBaseURL = "http://avatars.memoh.example"
	if err := localHTTPCDN.ValidateWithOptions(iam.ValidateOptions{IsDev: false, AllowPrivateHTTP: false}); err == nil || !strings.Contains(err.Error(), "public_base_url") {
		t.Fatalf("expected http public_base_url to fail under strict TLS, got %v", err)
	}
	if err := localHTTPCDN.ValidateWithOptions(iam.ValidateOptions{IsDev: false, AllowPrivateHTTP: true}); err != nil {
		t.Fatalf("expected http public_base_url to pass under private_network, got %v", err)
	}

	// Dev HTTP loopback S3 avatar_storage passes in dev, fails in strict prod.
	devStor := baseProd
	devStor.AvatarStorage = storage.StoreConfig{
		Driver: storage.DriverS3,
		S3: storage.S3StoreConfig{
			Endpoint:        "http://127.0.0.1:19000",
			Bucket:          "memoh-avatars",
			Region:          "us-east-1",
			AccessKeyID:     "dev-access",
			SecretAccessKey: config.NewSecret("dev-secret-key"),
		},
	}
	if err := devStor.ValidateWithOptions(iam.ValidateOptions{IsDev: true}); err != nil {
		t.Fatalf("dev avatar_storage failed in dev: %v", err)
	}
	if err := devStor.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err == nil || !strings.Contains(err.Error(), "avatar_storage") {
		t.Fatalf("expected dev avatar_storage to fail in strict prod, got %v", err)
	}

	// Valid production HTTPS S3 avatar_storage with optional HTTPS CDN public_base_url passes in strict prod.
	prodStor := baseProd
	prodStor.AvatarStorage = storage.StoreConfig{
		Driver:        storage.DriverS3,
		PublicBaseURL: "https://avatars.memoh.example",
		S3: storage.S3StoreConfig{
			Endpoint:        "https://s3.us-east-1.amazonaws.com",
			Bucket:          "memoh-prod-avatars",
			Region:          "us-east-1",
			AccessKeyID:     "AKIA9876543210PROD",
			SecretAccessKey: config.NewSecret("prod-strong-secret-key-9f8e7d6c5b4a"),
		},
	}
	if err := prodStor.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err != nil {
		t.Fatalf("valid prod avatar_storage failed: %v", err)
	}

	// Private-network HTTP S3 avatar_storage with non-dev credentials passes only when AllowPrivateHTTP=true.
	privStor := prodStor
	privStor.AvatarStorage.S3.Endpoint = "http://rustfs.internal:9000"
	if err := privStor.ValidateWithOptions(iam.ValidateOptions{IsDev: false, AllowPrivateHTTP: false}); err == nil {
		t.Fatal("expected private HTTP avatar_storage to fail when AllowPrivateHTTP=false")
	}
	if err := privStor.ValidateWithOptions(iam.ValidateOptions{IsDev: false, AllowPrivateHTTP: true}); err != nil {
		t.Fatalf("expected private HTTP avatar_storage to pass when AllowPrivateHTTP=true, got %v", err)
	}

	// Unconfigured avatar_storage with negative max_upload_bytes fails fast instead of being silently skipped.
	negUnconfigured := baseProd
	negUnconfigured.AvatarStorage.MaxUploadBytes = -1
	if err := negUnconfigured.ValidateWithOptions(iam.ValidateOptions{IsDev: true}); err == nil || !strings.Contains(err.Error(), "avatar_storage") {
		t.Fatalf("expected negative max_upload_bytes on unconfigured avatar_storage to fail, got %v", err)
	}

	// Configured avatar_storage (both S3 and local) must allow at least AvatarMaxBytes and image/webp.
	for _, base := range []iam.Config{prodStor, localCfg} {
		tooSmall := base
		tooSmall.AvatarStorage.MaxUploadBytes = 1024
		if err := tooSmall.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err == nil || !strings.Contains(err.Error(), "max_upload_bytes") {
			t.Fatalf("expected driver=%s max_upload_bytes < AvatarMaxBytes to fail, got %v", base.AvatarStorage.Driver, err)
		}

		wrongMime := base
		wrongMime.AvatarStorage.AllowedContentTypes = []string{"image/jpeg"}
		if err := wrongMime.ValidateWithOptions(iam.ValidateOptions{IsDev: false}); err == nil || !strings.Contains(err.Error(), "image/webp") {
			t.Fatalf("expected driver=%s allowed_content_types omitting image/webp to fail, got %v", base.AvatarStorage.Driver, err)
		}
	}
}

func TestOperationalTimingConfigDefaultsBoundsAndDocTags(t *testing.T) {
	t.Parallel()

	def := iam.DefaultConfig()
	if def.SessionIdleTTLHours != 168 ||
		def.SessionMaxTTLHours != 720 ||
		def.SecurityAlertTTLHours != 24 ||
		def.OTPTTLMinutes != 10 ||
		def.StepUpWindowMinutes != 5 ||
		def.DefaultPATExpiryDays != 90 ||
		def.MaxPATExpiryDays != 365 ||
		def.TenantDeleteGraceDays != 7 ||
		def.InvitationTTLHours != 168 ||
		def.OAuthStateTTLMinutes != 10 ||
		def.EmailChangeTTLMinutes != 20 ||
		def.FactorChallengeTTLMinutes != 5 ||
		def.FirstFactorWindowMinutes != 15 ||
		def.SignupTicketTTLMinutes != 15 ||
		def.DeviceCodeTTLMinutes != 10 ||
		def.DevicePollIntervalSeconds != 5 ||
		def.PATRotationGraceMinutes == nil || *def.PATRotationGraceMinutes != 5 ||
		def.PATMaxRotationGraceHours != 24 ||
		def.RateLimitWindow != 10*time.Minute ||
		def.DevicePollRateLimitWindow != time.Minute ||
		def.CleanupInterval != time.Hour ||
		def.CleanupTimeout != 30*time.Second ||
		def.CleanupBatchLimit != 2000 ||
		def.PurgeSweeperInterval != 15*time.Minute {
		t.Fatalf("unexpected default timing config: %+v", def)
	}

	// Zero values for all optional operational timing knobs default cleanly and pass validation.
	zeroed := devTestConfig()
	zeroed.SessionIdleTTLHours = 0
	zeroed.SessionMaxTTLHours = 0
	zeroed.SecurityAlertTTLHours = 0
	zeroed.OTPTTLMinutes = 0
	zeroed.StepUpWindowMinutes = 0
	zeroed.DefaultPATExpiryDays = 0
	zeroed.MaxPATExpiryDays = 0
	zeroed.TenantDeleteGraceDays = 0
	zeroed.InvitationTTLHours = 0
	zeroed.OAuthStateTTLMinutes = 0
	zeroed.EmailChangeTTLMinutes = 0
	zeroed.FactorChallengeTTLMinutes = 0
	zeroed.FirstFactorWindowMinutes = 0
	zeroed.SignupTicketTTLMinutes = 0
	zeroed.DeviceCodeTTLMinutes = 0
	zeroed.DevicePollIntervalSeconds = 0
	zeroed.PATRotationGraceMinutes = nil
	zeroed.PATMaxRotationGraceHours = 0
	zeroed.RateLimitWindow = 0
	zeroed.DevicePollRateLimitWindow = 0
	zeroed.CleanupInterval = 0
	zeroed.CleanupTimeout = 0
	zeroed.CleanupBatchLimit = 0
	zeroed.PurgeSweeperInterval = 0
	if err := zeroed.Validate(); err != nil {
		t.Fatalf("expected zeroed operational timing fields to default cleanly, got %v", err)
	}

	// Boundary valid cases including idle == max, max == 8760, step_up == idle*60, and exact min/max edges.
	validCases := []struct {
		name   string
		mutate func(*iam.Config)
	}{
		{"fixed_session_idle_eq_max", func(c *iam.Config) { c.SessionIdleTTLHours = 24; c.SessionMaxTTLHours = 24 }},
		{"min_idle_and_max_step_up", func(c *iam.Config) { c.SessionIdleTTLHours = 1; c.SessionMaxTTLHours = 1; c.StepUpWindowMinutes = 60 }},
		{"max_session_365d", func(c *iam.Config) { c.SessionIdleTTLHours = 8760; c.SessionMaxTTLHours = 8760 }},
		{"min_all_windows", func(c *iam.Config) {
			c.SecurityAlertTTLHours = 1
			c.OTPTTLMinutes = 1
			c.DefaultPATExpiryDays = 1
			c.MaxPATExpiryDays = 1
			c.TenantDeleteGraceDays = 1
			c.InvitationTTLHours = 1
			c.OAuthStateTTLMinutes = 1
			c.EmailChangeTTLMinutes = 1
			c.FactorChallengeTTLMinutes = 1
			c.FirstFactorWindowMinutes = 1
			c.SignupTicketTTLMinutes = 1
			c.DeviceCodeTTLMinutes = 1
			c.DevicePollIntervalSeconds = 1
			c.PATRotationGraceMinutes = new(0)
			c.PATMaxRotationGraceHours = 1
			c.RateLimitWindow = 10 * time.Second
			c.DevicePollRateLimitWindow = 10 * time.Second
			c.CleanupInterval = time.Minute
			c.CleanupTimeout = 5 * time.Second
			c.CleanupBatchLimit = 1
			c.PurgeSweeperInterval = time.Minute
		}},
		{"max_all_windows", func(c *iam.Config) {
			c.SecurityAlertTTLHours = 168
			c.OTPTTLMinutes = 60
			c.StepUpWindowMinutes = 60
			c.DefaultPATExpiryDays = 365
			c.MaxPATExpiryDays = 365
			c.TenantDeleteGraceDays = 90
			c.InvitationTTLHours = 720
			c.OAuthStateTTLMinutes = 60
			c.EmailChangeTTLMinutes = 120
			c.FactorChallengeTTLMinutes = 30
			c.FirstFactorWindowMinutes = 60
			c.SignupTicketTTLMinutes = 60
			c.DeviceCodeTTLMinutes = 60
			c.DevicePollIntervalSeconds = 60
			c.PATMaxRotationGraceHours = 168
			c.PATRotationGraceMinutes = new(168 * 60)
			c.RateLimitWindow = 24 * time.Hour
			c.DevicePollRateLimitWindow = time.Hour
			c.CleanupInterval = 24 * time.Hour
			c.CleanupTimeout = 10 * time.Minute
			c.CleanupBatchLimit = 50000
			c.PurgeSweeperInterval = 24 * time.Hour
		}},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			cfg := devTestConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("expected valid timing config %s to pass, got %v", tc.name, err)
			}
		})
	}

	// Out-of-bounds and cross-field constraint violations must fail validation.
	invalidCases := []struct {
		name   string
		mutate func(*iam.Config)
	}{
		{"session_idle_negative", func(c *iam.Config) { c.SessionIdleTTLHours = -1 }},
		{"session_max_negative", func(c *iam.Config) { c.SessionMaxTTLHours = -1 }},
		{"session_idle_gt_max", func(c *iam.Config) { c.SessionIdleTTLHours = 721; c.SessionMaxTTLHours = 720 }},
		{"session_idle_gt_default_max", func(c *iam.Config) { c.SessionIdleTTLHours = 721; c.SessionMaxTTLHours = 0 }},
		{"session_max_lt_default_idle", func(c *iam.Config) { c.SessionIdleTTLHours = 0; c.SessionMaxTTLHours = 24 }},
		{"session_max_gt_8760", func(c *iam.Config) { c.SessionMaxTTLHours = 8761 }},
		{"security_alert_negative", func(c *iam.Config) { c.SecurityAlertTTLHours = -1 }},
		{"security_alert_gt_168", func(c *iam.Config) { c.SecurityAlertTTLHours = 169 }},
		{"otp_ttl_negative", func(c *iam.Config) { c.OTPTTLMinutes = -1 }},
		{"otp_ttl_gt_60", func(c *iam.Config) { c.OTPTTLMinutes = 61 }},
		{"step_up_negative", func(c *iam.Config) { c.StepUpWindowMinutes = -1 }},
		{"step_up_gt_60", func(c *iam.Config) { c.StepUpWindowMinutes = 61 }},
		{"pat_default_gt_max", func(c *iam.Config) { c.DefaultPATExpiryDays = 31; c.MaxPATExpiryDays = 30 }},
		{"pat_max_gt_365", func(c *iam.Config) { c.MaxPATExpiryDays = 366 }},
		{"tenant_delete_grace_gt_90", func(c *iam.Config) { c.TenantDeleteGraceDays = 91 }},
		{"invitation_ttl_gt_720", func(c *iam.Config) { c.InvitationTTLHours = 721 }},
		{"oauth_state_ttl_gt_60", func(c *iam.Config) { c.OAuthStateTTLMinutes = 61 }},
		{"email_change_ttl_gt_120", func(c *iam.Config) { c.EmailChangeTTLMinutes = 121 }},
		{"factor_challenge_ttl_gt_30", func(c *iam.Config) { c.FactorChallengeTTLMinutes = 31 }},
		{"first_factor_window_gt_60", func(c *iam.Config) { c.FirstFactorWindowMinutes = 61 }},
		{"device_code_ttl_gt_60", func(c *iam.Config) { c.DeviceCodeTTLMinutes = 61 }},
		{"device_poll_interval_gt_60", func(c *iam.Config) { c.DevicePollIntervalSeconds = 61 }},
		{"pat_rotation_grace_gt_max", func(c *iam.Config) { c.PATMaxRotationGraceHours = 2; c.PATRotationGraceMinutes = new(121) }},
		{"pat_max_rotation_grace_gt_168", func(c *iam.Config) { c.PATMaxRotationGraceHours = 169 }},
		{"rate_limit_window_below_10s", func(c *iam.Config) { c.RateLimitWindow = 9 * time.Second }},
		{"rate_limit_window_above_24h", func(c *iam.Config) { c.RateLimitWindow = 25 * time.Hour }},
		{"rate_limit_window_negative", func(c *iam.Config) { c.RateLimitWindow = -time.Second }},
		{"device_poll_rate_limit_below_10s", func(c *iam.Config) { c.DevicePollRateLimitWindow = 9 * time.Second }},
		{"device_poll_rate_limit_above_1h", func(c *iam.Config) { c.DevicePollRateLimitWindow = 61 * time.Minute }},
		{"cleanup_interval_below_1m", func(c *iam.Config) { c.CleanupInterval = 59 * time.Second }},
		{"cleanup_interval_above_24h", func(c *iam.Config) { c.CleanupInterval = 25 * time.Hour }},
		{"cleanup_timeout_below_5s", func(c *iam.Config) { c.CleanupTimeout = 4 * time.Second }},
		{"cleanup_timeout_above_10m", func(c *iam.Config) { c.CleanupTimeout = 11 * time.Minute }},
		{"cleanup_batch_limit_negative", func(c *iam.Config) { c.CleanupBatchLimit = -1 }},
		{"cleanup_batch_limit_gt_50000", func(c *iam.Config) { c.CleanupBatchLimit = 50001 }},
		{"purge_sweeper_interval_below_1m", func(c *iam.Config) { c.PurgeSweeperInterval = 59 * time.Second }},
		{"purge_sweeper_interval_above_24h", func(c *iam.Config) { c.PurgeSweeperInterval = 25 * time.Hour }},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			cfg := devTestConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected invalid timing config %s to fail validation", tc.name)
			}
		})
	}

	// All timing and cleanup fields must carry explicit doc tags for schema generation.
	cfgType := reflect.TypeFor[iam.Config]()
	for _, fieldName := range []string{
		"SessionIdleTTLHours", "SessionMaxTTLHours", "SecurityAlertTTLHours",
		"OTPTTLMinutes", "StepUpWindowMinutes",
		"DefaultPATExpiryDays", "MaxPATExpiryDays", "TenantDeleteGraceDays", "InvitationTTLHours",
		"OAuthStateTTLMinutes", "EmailChangeTTLMinutes", "FactorChallengeTTLMinutes", "FirstFactorWindowMinutes",
		"SignupTicketTTLMinutes", "DeviceCodeTTLMinutes", "DevicePollIntervalSeconds",
		"PATRotationGraceMinutes", "PATMaxRotationGraceHours",
		"RateLimitWindow", "DevicePollRateLimitWindow",
		"CleanupInterval", "CleanupTimeout", "CleanupBatchLimit", "PurgeSweeperInterval",
	} {
		field, ok := cfgType.FieldByName(fieldName)
		if !ok || strings.TrimSpace(field.Tag.Get("doc")) == "" {
			t.Errorf("Config.%s is missing doc struct tag", fieldName)
		}
	}
}
