package storage_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func TestStoreConfigDisabledAndUnknownDriver(t *testing.T) {
	t.Parallel()

	zero := storage.StoreConfig{}
	def := storage.DefaultStoreConfig()
	for name, cfg := range map[string]storage.StoreConfig{
		"zero":    zero,
		"default": def,
		"none":    {Driver: storage.DriverNone},
		"none_with_domain_limits": {
			Driver:              storage.DriverNone,
			MaxUploadBytes:      2 << 20,
			AllowedContentTypes: []string{"image/png"},
		},
	} {
		if cfg.EffectiveDriver() != storage.DriverNone {
			t.Fatalf("%s: EffectiveDriver() = %q, want none", name, cfg.EffectiveDriver())
		}
		if cfg.IsConfigured() {
			t.Fatalf("%s: expected IsConfigured()=false", name)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s: Validate() failed: %v", name, err)
		}
		if err := cfg.ValidateEnv(false); err != nil {
			t.Fatalf("%s: ValidateEnv(false) failed: %v", name, err)
		}
		if err := cfg.ValidateEnv(true); err != nil {
			t.Fatalf("%s: ValidateEnv(true) failed: %v", name, err)
		}
		if err := cfg.ValidateEnvWithTransport(false, true); err != nil {
			t.Fatalf("%s: ValidateEnvWithTransport(false, true) failed: %v", name, err)
		}
		st, closeStore, err := storage.NewOptionalStore(cfg)
		if err != nil || st != nil || closeStore != nil {
			t.Fatalf("%s: NewOptionalStore() = (store=%v, hasCloser=%v, err=%v), want (nil, false, nil)", name, st, closeStore != nil, err)
		}
		if _, _, err := storage.NewStore(cfg); err == nil {
			t.Fatalf("%s: expected NewStore() on disabled driver to fail", name)
		}
	}

	// Unknown or malformed drivers must fail closed everywhere.
	for _, badDriver := range []string{"gcs", "disk", "filesystem", "\nlocal", "s3\x00"} {
		cfg := storage.DefaultStoreConfig()
		cfg.Driver = badDriver
		if !cfg.IsConfigured() {
			t.Fatalf("driver %q: expected IsConfigured()=true", badDriver)
		}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("driver %q: expected Validate() error", badDriver)
		}
		if err := cfg.ValidateEnv(true); err == nil {
			t.Fatalf("driver %q: expected ValidateEnv(true) error", badDriver)
		}
		if _, _, err := storage.NewOptionalStore(cfg); err == nil {
			t.Fatalf("driver %q: expected NewOptionalStore() error", badDriver)
		}
	}

	// Invalid limits still fail fast when driver is none.
	for name, cfg := range map[string]storage.StoreConfig{
		"negative_max_upload_bytes": {MaxUploadBytes: -1},
		"invalid_mime_entry":        {AllowedContentTypes: []string{"not-a-mime"}},
		"control_char_mime_entry":   {AllowedContentTypes: []string{"image/png\r\n"}},
	} {
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s: expected Validate() error", name)
		}
		if err := cfg.ValidateEnv(false); err == nil {
			t.Fatalf("%s: expected ValidateEnv(false) error", name)
		}
		if _, _, err := storage.NewOptionalStore(cfg); err == nil {
			t.Fatalf("%s: expected NewOptionalStore() error", name)
		}
	}

	// Setting local, s3, or public_base_url while driver is empty/none must fail fast.
	for name, cfg := range map[string]storage.StoreConfig{
		"none_with_local_dir":       {Local: storage.LocalConfig{Dir: "/var/lib/memoh/avatars"}},
		"none_with_public_base_url": {PublicBaseURL: "https://cdn.example.com"},
		"none_with_s3_endpoint":     {S3: storage.S3StoreConfig{Endpoint: "https://r2.example.com"}},
		"none_with_s3_bucket":       {S3: storage.S3StoreConfig{Bucket: "avatars"}},
		"none_with_s3_access_key":   {S3: storage.S3StoreConfig{AccessKeyID: "AKIAEXAMPLE123"}},
		"none_with_s3_secret":       {S3: storage.S3StoreConfig{SecretAccessKey: config.NewSecret("prod-secret-999")}},
		"none_with_s3_path_style":   {S3: storage.S3StoreConfig{UsePathStyle: true}},
		"none_with_s3_region":       {S3: storage.S3StoreConfig{Region: "us-east-1"}},
		"none_with_s3_http":         {S3: storage.S3StoreConfig{HTTP: httpclient.Config{Timeout: 5 * time.Second}}},
		"none_with_s3_neg_http":     {S3: storage.S3StoreConfig{HTTP: httpclient.Config{Timeout: -5 * time.Second}}},
	} {
		if !cfg.IsConfigured() {
			t.Fatalf("%s: expected IsConfigured()=true for contradictory fields", name)
		}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s: expected Validate() error", name)
		} else if name == "none_with_s3_neg_http" && strings.Contains(err.Error(), "httpclient:") {
			t.Fatalf("%s: unexpected redundant httpclient error on none driver: %v", name, err)
		}
		if err := cfg.ValidateEnv(true); err == nil {
			t.Fatalf("%s: expected ValidateEnv(true) error", name)
		}
		if _, _, err := storage.NewOptionalStore(cfg); err == nil {
			t.Fatalf("%s: expected NewOptionalStore() error", name)
		}
	}
}

func TestStoreConfigLocalDriverValidationAndConstruction(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	valid := storage.DefaultStoreConfig()
	valid.Driver = storage.DriverLocal
	valid.Local.Dir = dir
	valid.PublicBaseURL = "HTTPS://avatars.example.com/static///"

	if !valid.IsConfigured() || valid.EffectiveDriver() != storage.DriverLocal {
		t.Fatalf("unexpected local config state: configured=%v driver=%q", valid.IsConfigured(), valid.EffectiveDriver())
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid local Validate() failed: %v", err)
	}
	if err := valid.ValidateEnv(false); err != nil {
		t.Fatalf("valid local ValidateEnv(false) failed: %v", err)
	}
	if got := valid.NormalizedPublicBaseURL(); got != "https://avatars.example.com/static" {
		t.Fatalf("NormalizedPublicBaseURL() = %q, want https://avatars.example.com/static", got)
	}

	st, closeStore, err := storage.NewOptionalStore(valid)
	if err != nil {
		t.Fatalf("NewOptionalStore(local) failed: %v", err)
	}
	if closeStore == nil {
		t.Fatal("NewOptionalStore(local) returned nil closer")
	}
	if _, ok := st.(*storage.LocalStore); !ok {
		t.Fatalf("expected *storage.LocalStore, got %T", st)
	}
	t.Cleanup(func() { _ = closeStore() })

	// Minimal literal StoreConfig resolves defaults in NewStore and returns an explicit closer.
	minimal, closeMinimal, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("NewStore(minimal local) failed: %v", err)
	}
	if minimal == nil || closeMinimal == nil {
		t.Fatalf("NewStore(minimal local) returned store=%v hasCloser=%v", minimal, closeMinimal != nil)
	}
	t.Cleanup(func() { _ = closeMinimal() })

	badLocalCases := map[string]func(*storage.StoreConfig){
		"missing_dir":        func(c *storage.StoreConfig) { c.Local.Dir = "" },
		"whitespace_dir":     func(c *storage.StoreConfig) { c.Local.Dir = "   " },
		"nul_in_dir":         func(c *storage.StoreConfig) { c.Local.Dir = "/tmp/a\x00b" },
		"newline_in_dir":     func(c *storage.StoreConfig) { c.Local.Dir = "/tmp/a\nb" },
		"zero_max_upload":    func(c *storage.StoreConfig) { c.MaxUploadBytes = 0 },
		"with_s3_endpoint":   func(c *storage.StoreConfig) { c.S3.Endpoint = "https://r2.example.com" },
		"with_s3_bucket":     func(c *storage.StoreConfig) { c.S3.Bucket = "avatars" },
		"with_s3_access_key": func(c *storage.StoreConfig) { c.S3.AccessKeyID = "AKIA123" },
		"with_s3_secret":     func(c *storage.StoreConfig) { c.S3.SecretAccessKey = config.NewSecret("secret-val") },
		"with_s3_path_style": func(c *storage.StoreConfig) { c.S3.UsePathStyle = true },
		"with_s3_region":     func(c *storage.StoreConfig) { c.S3.Region = "us-east-1" },
		"with_s3_http":       func(c *storage.StoreConfig) { c.S3.HTTP.Timeout = 30 * time.Second },
	}
	for name, mutate := range badLocalCases {
		cfg := valid
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("case %s: expected Validate() error", name)
		}
	}
	// Cross-driver S3 fields must also be rejected by NewStore even when Resolve runs.
	s3LeakCfg := valid
	s3LeakCfg.S3.HTTP = httpclient.Config{Timeout: 10 * time.Second}
	if _, _, err := storage.NewStore(s3LeakCfg); err == nil {
		t.Fatal("expected NewStore to reject local driver with partial S3.HTTP settings")
	}
}

func TestStoreConfigS3DriverValidationAndReuseClient(t *testing.T) {
	t.Parallel()

	validS3 := func() storage.StoreConfig {
		cfg := storage.DefaultStoreConfig()
		cfg.Driver = storage.DriverS3
		cfg.PublicBaseURL = "https://avatars.example.com/"
		cfg.S3 = storage.S3StoreConfig{
			Endpoint:        "https://r2.example.com",
			Region:          "auto",
			Bucket:          "prod-avatars",
			AccessKeyID:     "AKIAPRODKEY123456789",
			SecretAccessKey: config.NewSecret("prod-real-secret-value-xyz987"),
			UsePathStyle:    true,
			HTTP:            httpclient.DefaultTrustedConfig(),
		}
		return cfg
	}

	cfg := validS3()
	if formatted := fmt.Sprintf("%+v", cfg); strings.Contains(formatted, "prod-real-secret-value-xyz987") {
		t.Fatalf("StoreConfig SecretAccessKey leaked in fmt output: %s", formatted)
	}
	if err := cfg.ValidateEnv(false); err != nil {
		t.Fatalf("valid prod S3 StoreConfig failed ValidateEnv(false): %v", err)
	}

	// Empty S3 settings with driver=s3 must fail closed (never treated as unconfigured).
	emptyS3 := storage.DefaultStoreConfig()
	emptyS3.Driver = storage.DriverS3
	if err := emptyS3.ValidateEnv(true); err == nil {
		t.Fatal("expected driver=s3 with empty S3 settings to fail ValidateEnv(true)")
	}
	if _, _, err := storage.NewOptionalStore(emptyS3); err == nil {
		t.Fatal("expected NewOptionalStore(driver=s3 with empty S3) to fail")
	}

	// Cross-driver local.dir set with driver=s3 must fail.
	withLocal := validS3()
	withLocal.Local.Dir = "/var/lib/memoh/avatars"
	if err := withLocal.ValidateEnv(true); err == nil {
		t.Fatal("expected driver=s3 with local.dir to fail")
	}

	// Control characters in AllowedContentTypes and S3.Region must fail closed even across Resolve/NewStore.
	for _, badCT := range []string{"image/png\r\n", "image/png; \r\nX-Evil: 1"} {
		badCTCfg := validS3()
		badCTCfg.AllowedContentTypes = []string{badCT}
		if err := badCTCfg.Validate(); err == nil {
			t.Fatalf("driver=s3 allowed_content_types %q: expected Validate() error", badCT)
		}
		if err := badCTCfg.ValidateEnv(true); err == nil {
			t.Fatalf("driver=s3 allowed_content_types %q: expected ValidateEnv(true) error", badCT)
		}
		if _, _, err := storage.NewStore(badCTCfg); err == nil {
			t.Fatalf("driver=s3 allowed_content_types %q: expected NewStore() error", badCT)
		}
	}
	for _, badRegion := range []string{"\r\n", "\t", "us-east-1\n"} {
		badRegionCfg := validS3()
		badRegionCfg.S3.Region = badRegion
		if err := badRegionCfg.Resolve().Validate(); err == nil {
			t.Fatalf("driver=s3 region %q: Resolve() must not mask control chars", badRegion)
		}
		if _, _, err := storage.NewStore(badRegionCfg); err == nil {
			t.Fatalf("driver=s3 region %q: expected NewStore() error", badRegion)
		}
		if _, _, err := storage.NewOptionalStore(badRegionCfg); err == nil {
			t.Fatalf("driver=s3 region %q: expected NewOptionalStore() error", badRegion)
		}
	}

	// Non-dev TLS, loopback, and weak credential rules on S3.
	lanS3 := validS3()
	lanS3.S3.Endpoint = "http://rustfs:9000"
	lanS3.PublicBaseURL = "http://avatars.lan:8080"
	if err := lanS3.ValidateEnv(false); err == nil {
		t.Fatal("expected strict TLS ValidateEnv(false) to reject plain HTTP S3 and public_base_url")
	}
	if err := lanS3.ValidateEnvWithTransport(false, true); err != nil {
		t.Fatalf("ValidateEnvWithTransport(false, true) rejected valid private-network S3 config: %v", err)
	}
	weakLanS3 := lanS3
	weakLanS3.S3.SecretAccessKey = config.NewSecret("changeme")
	if err := weakLanS3.ValidateEnvWithTransport(false, true); err == nil {
		t.Fatal("expected ValidateEnvWithTransport(false, true) to reject weak S3 secret outside dev")
	}

	// NewStore(DriverS3) reuses *storage.Client and signs PUT with optional headers end-to-end.
	const (
		ak     = "AKIASTORECONFIG123"
		sk     = "strong-s3-store-config-secret-key"
		region = "auto"
		bucket = "avatars"
	)
	var gotCacheControl string
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyIncomingSigV4Header(r, ak, sk, region) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		gotCacheControl = r.Header.Get("Cache-Control")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	srv.Start()

	s3Store, closeS3Store, err := storage.NewOptionalStore(storage.StoreConfig{
		Driver: storage.DriverS3,
		S3: storage.S3StoreConfig{
			Endpoint:        srv.URL,
			Bucket:          bucket,
			AccessKeyID:     ak,
			SecretAccessKey: config.NewSecret(sk),
			UsePathStyle:    true,
		},
	})
	if err != nil {
		t.Fatalf("NewOptionalStore(s3) failed: %v", err)
	}
	if closeS3Store == nil {
		t.Fatal("NewOptionalStore(s3) returned nil closer")
	}
	t.Cleanup(func() {
		if closeErr := closeS3Store(); closeErr != nil {
			t.Errorf("closeS3Store() failed: %v", closeErr)
		}
	})
	if _, ok := s3Store.(*storage.Client); !ok {
		t.Fatalf("expected *storage.Client for DriverS3, got %T", s3Store)
	}
	if err := s3Store.PutObject(t.Context(), storage.PutObjectInput{
		Key:           "users/u1/a.png",
		ContentType:   "image/png",
		Body:          bytes.NewReader([]byte("png")),
		ContentLength: 3,
		CacheControl:  "public, max-age=31536000, immutable",
	}); err != nil {
		t.Fatalf("s3Store.PutObject failed: %v", err)
	}
	if gotCacheControl != "public, max-age=31536000, immutable" {
		t.Fatalf("received Cache-Control = %q", gotCacheControl)
	}
}

func TestStoreConfigPublicBaseURLMatrixAndHelpers(t *testing.T) {
	t.Parallel()

	baseLocal := func(pub string) storage.StoreConfig {
		cfg := storage.DefaultStoreConfig()
		cfg.Driver = storage.DriverLocal
		cfg.Local.Dir = "/var/lib/memoh/avatars"
		cfg.PublicBaseURL = pub
		return cfg
	}

	// Syntactically invalid public_base_url values must fail even in dev.
	for _, badURL := range []string{
		"ftp://cdn.example.com",
		"/relative/avatars",
		"https://",
		"https://user:pass@cdn.example.com",
		"https://cdn.example.com?foo=bar",
		"https://cdn.example.com?",
		"https://cdn.example.com#frag",
		"https://cdn.example.com#",
		"https://cdn.example.com/\r\n",
		"https://cdn.example.com\x00",
		"https://cdn.example.com/with space",
		"https://cdn.example.com:",
		"https://cdn.example.com:/avatars",
		"https://[::1]:",
		"https://cdn.example.com:99999",
		"https://cdn.example.com:abc",
	} {
		cfg := baseLocal(badURL)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("public_base_url %q: expected Validate() error", badURL)
		}
		if err := cfg.ValidateEnv(true); err == nil {
			t.Fatalf("public_base_url %q: expected ValidateEnv(true) error", badURL)
		}
		if got := cfg.NormalizedPublicBaseURL(); got != "" {
			t.Fatalf("invalid public_base_url %q: NormalizedPublicBaseURL() = %q, want empty", badURL, got)
		}
	}

	// Encoded paths must still normalize without stale RawPath trailing slashes.
	encodedCfg := baseLocal("https://cdn.example.com/a%2Fb///")
	if err := encodedCfg.ValidateEnv(false); err != nil {
		t.Fatalf("encoded public_base_url failed ValidateEnv(false): %v", err)
	}
	if got := encodedCfg.NormalizedPublicBaseURL(); strings.HasSuffix(got, "/") || got == "" {
		t.Fatalf("encoded public_base_url NormalizedPublicBaseURL() = %q, want non-empty without trailing slash", got)
	}

	// Non-HTTPS or loopback/unspecified hosts are rejected when !isDev && !allowPrivateHTTP,
	// and permitted when isDev || allowPrivateHTTP.
	for _, envURL := range []string{
		"http://cdn.example.com",
		"https://localhost:8443",
		"https://sub.localhost",
		"https://127.0.0.1:8443",
		"https://[::1]:8443",
		"https://0.0.0.0:8443",
		"https://[::]:8443",
	} {
		cfg := baseLocal(envURL)
		if err := cfg.ValidateEnv(false); err == nil {
			t.Fatalf("public_base_url %q: expected ValidateEnv(false) error", envURL)
		}
		if err := cfg.ValidateEnv(true); err != nil {
			t.Fatalf("public_base_url %q: expected ValidateEnv(true) pass, got %v", envURL, err)
		}
		if err := cfg.ValidateEnvWithTransport(false, true); err != nil {
			t.Fatalf("public_base_url %q: expected ValidateEnvWithTransport(false, true) pass, got %v", envURL, err)
		}
	}

	// Resolve does not alias AllowedContentTypes, and AllowsContentType supports exact + wildcard matches.
	raw := storage.StoreConfig{
		Driver:              "LOCAL",
		Local:               storage.LocalConfig{Dir: "/tmp/avatars"},
		AllowedContentTypes: []string{"image/png", "image/*"},
	}
	resolved := raw.Resolve()
	raw.AllowedContentTypes[0] = "text/plain"
	if resolved.Driver != storage.DriverLocal || resolved.MaxUploadBytes != storage.DefaultStoreConfig().MaxUploadBytes {
		t.Fatalf("unexpected resolved StoreConfig: %+v", resolved)
	}
	if !slices.Equal(resolved.AllowedContentTypes, []string{"image/png", "image/*"}) {
		t.Fatalf("Resolve aliased AllowedContentTypes: %v", resolved.AllowedContentTypes)
	}
	if !resolved.AllowsContentType("IMAGE/PNG; charset=binary") || !resolved.AllowsContentType("image/webp") || resolved.AllowsContentType("application/pdf") || resolved.AllowsContentType("") {
		t.Fatal("unexpected AllowsContentType result")
	}
	if !(storage.StoreConfig{}).AllowsContentType("image/png") {
		t.Fatal("empty AllowedContentTypes must permit valid MIME types")
	}
}

func TestS3TargetsOverlap(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a    storage.S3StoreConfig
		b    storage.Config
		want bool
	}{
		{
			name: "default_https_port_and_trailing_slash_match",
			a:    storage.S3StoreConfig{Endpoint: "HTTPS://S3.Example.com:443/", Bucket: "Shared-Bucket"},
			b:    storage.Config{Endpoint: "https://s3.example.com", Bucket: "shared-bucket"},
			want: true,
		},
		{
			name: "default_http_port_matches_public_endpoint",
			a:    storage.S3StoreConfig{Endpoint: "http://minio.internal:80/s3/", Bucket: "assets"},
			b:    storage.Config{Endpoint: "https://other.internal", PublicEndpoint: "http://minio.internal/s3", Bucket: "assets"},
			want: true,
		},
		{
			name: "non_default_ports_differ",
			a:    storage.S3StoreConfig{Endpoint: "https://s3.example.com:9000", Bucket: "assets"},
			b:    storage.Config{Endpoint: "https://s3.example.com:9001", Bucket: "assets"},
			want: false,
		},
		{
			name: "different_buckets_do_not_overlap",
			a:    storage.S3StoreConfig{Endpoint: "https://s3.example.com", Bucket: "avatars"},
			b:    storage.Config{Endpoint: "https://s3.example.com", Bucket: "reports"},
			want: false,
		},
		{
			name: "empty_bucket_or_endpoint_returns_false",
			a:    storage.S3StoreConfig{Endpoint: "", Bucket: "avatars"},
			b:    storage.Config{Endpoint: "https://s3.example.com", Bucket: "avatars"},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := storage.S3TargetsOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("S3TargetsOverlap(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
