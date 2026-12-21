package config_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-viper/mapstructure/v2"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

var errPoolMinConns = errors.New("pool.min_conns must be between 0 and pool.max_conns")

type sampleHTTPConfig struct {
	PublicAddr   string        `json:"public_addr"`
	WriteTimeout time.Duration `json:"write_timeout"`
	TLSEnabled   bool          `json:"tls_enabled"`
}

type samplePoolConfig struct {
	MinConns int `json:"min_conns"`
	MaxConns int `json:"max_conns"`
}

type sampleCfg struct {
	Env      string           `json:"env"`
	Features []string         `json:"features"`
	HTTP     sampleHTTPConfig `json:"http"`
	Pool     samplePoolConfig `json:"pool"`
	APIKey   config.Secret    `json:"api_key"`
}

func defaultSampleCfg() sampleCfg {
	return sampleCfg{
		Env:      "local",
		Features: []string{"audit", "rbac"},
		HTTP: sampleHTTPConfig{
			PublicAddr:   ":8080",
			WriteTimeout: 15 * time.Second,
			TLSEnabled:   true,
		},
		Pool: samplePoolConfig{
			MinConns: 2,
			MaxConns: 20,
		},
	}
}

func (c sampleCfg) Validate() error {
	if strings.TrimSpace(c.Env) == "" {
		return errors.New("env is required")
	}
	if c.Pool.MaxConns < 1 {
		return errors.New("pool.max_conns must be >= 1")
	}
	if c.Pool.MinConns < 0 || c.Pool.MinConns > c.Pool.MaxConns {
		return errPoolMinConns
	}
	return nil
}

func TestConfigDefaultRetentionWhenOmittedInYAML(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "minimal.yaml")
	if err := os.WriteFile(yamlPath, []byte("env: staging\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(defaultSampleCfg(), []string{yamlPath}, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Env != "staging" {
		t.Fatalf("got env %q, want staging", cfg.Env)
	}
	if cfg.HTTP.PublicAddr != ":8080" || !cfg.HTTP.TLSEnabled || cfg.HTTP.WriteTimeout != 15*time.Second {
		t.Fatalf("expected omitted HTTP fields to retain defaults, got %+v", cfg.HTTP)
	}
	if cfg.Pool.MinConns != 2 || cfg.Pool.MaxConns != 20 {
		t.Fatalf("expected omitted Pool fields to retain defaults, got %+v", cfg.Pool)
	}
	if !slices.Equal(cfg.Features, []string{"audit", "rbac"}) {
		t.Fatalf("expected omitted slice to retain defaults, got %v", cfg.Features)
	}
}

func TestConfigYAMLOverridesDefaultsIncludingFalseAndZero(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "override.yaml")
	yamlBody := strings.Join([]string{
		"env: prod",
		"features:",
		"  - sso",
		"http:",
		"  public_addr: \":9443\"",
		"  write_timeout: 0s",
		"  tls_enabled: false",
		"pool:",
		"  min_conns: 0",
		"  max_conns: 64",
		"",
	}, "\n")
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(defaultSampleCfg(), []string{yamlPath}, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.HTTP.TLSEnabled {
		t.Fatal("expected YAML tls_enabled: false to override default-true bool")
	}
	if cfg.HTTP.WriteTimeout != 0 {
		t.Fatalf("expected YAML write_timeout: 0s to override default duration, got %v", cfg.HTTP.WriteTimeout)
	}
	if cfg.Pool.MinConns != 0 || cfg.Pool.MaxConns != 64 {
		t.Fatalf("unexpected pool overrides: %+v", cfg.Pool)
	}
	if !slices.Equal(cfg.Features, []string{"sso"}) {
		t.Fatalf("unexpected features slice override: %v", cfg.Features)
	}
}

func TestConfigEnvAndFileOverridesAndSecretRedaction(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "base.yaml")
	if err := os.WriteFile(yamlPath, []byte("env: staging\nhttp:\n  public_addr: \":8080\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(dir, "api_key.txt")
	if err := os.WriteFile(secretFile, []byte("sk-live-top-secret\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ③ Env (__ nested separator) overrides YAML.
	t.Setenv("APP_CFG_HTTP__PUBLIC_ADDR", ":9099")
	t.Setenv("APP_CFG_HTTP__TLS_ENABLED", "false")
	t.Setenv("APP_CFG_FEATURES", "alpha,beta")
	// ④ *_FILE (os.OpenRoot) overrides raw Env!
	t.Setenv("APP_CFG_API_KEY", "sk-stale-from-env")
	t.Setenv("APP_CFG_API_KEY_FILE", secretFile)

	cfg, err := config.Load(defaultSampleCfg(), []string{yamlPath}, "APP_CFG_")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.HTTP.PublicAddr != ":9099" {
		t.Fatalf("expected env override :9099, got %q", cfg.HTTP.PublicAddr)
	}
	if cfg.HTTP.TLSEnabled {
		t.Fatal("expected env APP_CFG_HTTP__TLS_ENABLED=false to override default true")
	}
	if !slices.Equal(cfg.Features, []string{"alpha", "beta"}) {
		t.Fatalf("expected comma-separated env slice override, got %v", cfg.Features)
	}
	if cfg.APIKey.ExposeSecret() != "sk-live-top-secret" {
		t.Fatalf("expected *_FILE to override raw env, got %q", cfg.APIKey.ExposeSecret())
	}

	// Verify Secret never leaks via fmt, json/v2, or slog.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("loaded", slog.Any("secret", cfg.APIKey))
	jb, marshalErr := json.Marshal(struct {
		APIKey config.Secret `json:"api_key"`
	}{APIKey: cfg.APIKey})
	if marshalErr != nil {
		t.Fatalf("json.Marshal(secret) failed: %v", marshalErr)
	}
	if !strings.Contains(string(jb), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in marshaled secret JSON, got %s", string(jb))
	}
	combined := fmt.Sprintf("%s | %#v | %s | %s", cfg.APIKey, cfg.APIKey, string(jb), logBuf.String())
	if strings.Contains(combined, "sk-live-top-secret") {
		t.Fatalf("secret leaked in formatted output: %s", combined)
	}
}

func TestConfigErrorUnusedRejectsUnknownKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	badYAML := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badYAML, []byte("env: dev\nunknown_typo_field: 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(defaultSampleCfg(), []string{badYAML}, "")
	if _, ok := errors.AsType[*mapstructure.DecodeError](err); !ok {
		t.Fatalf("expected config decode to reject unknown_typo_field, got %v", err)
	}
}

func TestConfigValidateRejectsInvalidCrossFieldCombinations(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	invalidYAML := filepath.Join(dir, "invalid_cross_field.yaml")
	if err := os.WriteFile(invalidYAML, []byte("pool:\n  min_conns: 32\n  max_conns: 8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(defaultSampleCfg(), []string{invalidYAML}, "")
	if !errors.Is(err, errPoolMinConns) {
		t.Fatalf("expected cross-field validation error on min_conns > max_conns, got %v", err)
	}
}

func TestWriteJSONSchemaFilePermissions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := config.WriteJSONSchemaFile(dir, "sample.schema.json", "https://example.com/schemas/sample.schema.json", "Sample Config", defaultSampleCfg()); err != nil {
		t.Fatalf("WriteJSONSchemaFile failed: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "sample.schema.json"))
	if err != nil {
		t.Fatalf("stat generated schema: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o644 != 0o644 || perm&0o111 != 0 {
		t.Fatalf("generated schema file mode = %o, want world-readable non-executable 0644", perm)
	}
}

func TestConfigZeroFilePureEnvBootAndStrictExplicitMissingPath(t *testing.T) {
	t.Setenv("ZERO_FILE_ENV", "production")
	t.Setenv("ZERO_FILE_HTTP__PUBLIC_ADDR", ":18080")
	t.Setenv("ZERO_FILE_HTTP__TLS_ENABLED", "false")
	t.Setenv("ZERO_FILE_API_KEY", "prod-zero-file-secret")

	cfg, err := config.Load(defaultSampleCfg(), nil, "ZERO_FILE_")
	if err != nil {
		t.Fatalf("zero-file Load(nil) failed: %v", err)
	}
	if cfg.Env != "production" || cfg.HTTP.PublicAddr != ":18080" || cfg.HTTP.TLSEnabled || cfg.APIKey.ExposeSecret() != "prod-zero-file-secret" {
		t.Fatalf("unexpected zero-file env config: %+v", cfg)
	}

	// Whitespace-only YAML path is ignored cleanly when loading purely from env.
	cfgEmptyPath, err := config.Load(defaultSampleCfg(), []string{"   "}, "ZERO_FILE_")
	if err != nil {
		t.Fatalf("zero-file Load(blank path) failed: %v", err)
	}
	if cfgEmptyPath.Env != "production" {
		t.Fatalf("blank path env = %q, want production", cfgEmptyPath.Env)
	}

	// Explicit missing YAML path MUST fail strictly (never silently swallowed).
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	_, missingErr := config.Load(defaultSampleCfg(), []string{missingPath}, "ZERO_FILE_")
	if !errors.Is(missingErr, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for explicit missing YAML path, got %v", missingErr)
	}
}

func TestConfigErrorUnusedK8sServiceLinkHint(t *testing.T) {
	t.Run("env_service_host_emits_hint", func(t *testing.T) {
		t.Setenv("K8S_LINK_A_SERVICE_HOST", "10.96.0.1")
		_, err := config.Load(defaultSampleCfg(), nil, "K8S_LINK_A_")
		if _, ok := errors.AsType[*mapstructure.DecodeError](err); !ok {
			t.Fatalf("expected *mapstructure.DecodeError, got %v", err)
		}
		if !strings.Contains(err.Error(), "enableServiceLinks: false") || !strings.Contains(err.Error(), "K8S_LINK_A_*") {
			t.Fatalf("expected enableServiceLinks hint in error, got %v", err)
		}
	})

	t.Run("env_prefixed_service_port_emits_hint", func(t *testing.T) {
		t.Setenv("K8S_LINK_B_API_SERVICE_PORT", "18080")
		_, err := config.Load(defaultSampleCfg(), nil, "K8S_LINK_B_")
		if _, ok := errors.AsType[*mapstructure.DecodeError](err); !ok {
			t.Fatalf("expected *mapstructure.DecodeError, got %v", err)
		}
		if !strings.Contains(err.Error(), "enableServiceLinks: false") {
			t.Fatalf("expected enableServiceLinks hint in error, got %v", err)
		}
	})

	t.Run("plain_env_typo_omits_k8s_hint", func(t *testing.T) {
		t.Setenv("K8S_LINK_C_UNKNOWN_TYPO", "1")
		_, err := config.Load(defaultSampleCfg(), nil, "K8S_LINK_C_")
		if _, ok := errors.AsType[*mapstructure.DecodeError](err); !ok {
			t.Fatalf("expected *mapstructure.DecodeError, got %v", err)
		}
		if strings.Contains(err.Error(), "enableServiceLinks") {
			t.Fatalf("did not expect enableServiceLinks hint for unrelated env typo, got %v", err)
		}
	})

	t.Run("yaml_service_host_omits_k8s_hint", func(t *testing.T) {
		badYAML := filepath.Join(t.TempDir(), "yaml_service_host.yaml")
		if err := os.WriteFile(badYAML, []byte("service_host: 10.96.0.1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(defaultSampleCfg(), []string{badYAML}, "K8S_LINK_D_")
		if _, ok := errors.AsType[*mapstructure.DecodeError](err); !ok {
			t.Fatalf("expected *mapstructure.DecodeError, got %v", err)
		}
		if strings.Contains(err.Error(), "enableServiceLinks") {
			t.Fatalf("did not expect enableServiceLinks hint for YAML key, got %v", err)
		}
	})
}
