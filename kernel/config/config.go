// Package config loads layered YAML/env/secret-file configuration and emits Draft 2020-12 JSON schemas.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

const (
	tagJSON            = "json"
	envFileSuffix      = "_FILE"
	envNestedDelimiter = "__"
)

// Validator is implemented by configuration structs that enforce startup invariants.
type Validator interface {
	// Validate enforces startup configuration invariants.
	Validate() error
}

// Load initializes configuration from defaults, overlays YAML files, environment variables
// (e.g. MEMOH_PUBLIC_HTTP__ADDR), and *_FILE secrets onto defaults, rejects unknown keys
// (ErrorUnused), and runs Validate().
// Double underscore "__" separates nested sections so snake_case field names stay intact.
func Load[T Validator](defaults T, yamlPaths []string, envPrefix string) (T, error) {
	var zero T
	k := koanf.New(".")

	for _, p := range yamlPaths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if err := k.Load(file.Provider(trimmed), yaml.Parser()); err != nil {
			return zero, fmt.Errorf("config: load yaml %q: %w", trimmed, err)
		}
	}

	if envPrefix != "" {
		if err := loadEnvAndFiles(k, envPrefix); err != nil {
			return zero, err
		}
	}

	out := defaults
	decCfg := &mapstructure.DecoderConfig{
		Result:           &out,
		TagName:          tagJSON,
		Squash:           true,
		ErrorUnused:      true,
		WeaklyTypedInput: true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
			mapstructure.TextUnmarshallerHookFunc(),
		),
	}
	if err := k.UnmarshalWithConf("", &out, koanf.UnmarshalConf{
		Tag:           tagJSON,
		DecoderConfig: decCfg,
	}); err != nil {
		return zero, fmt.Errorf("config: decode: %w", err)
	}

	if err := out.Validate(); err != nil {
		return zero, fmt.Errorf("config: validate: %w", err)
	}
	return out, nil
}

func loadEnvAndFiles(k *koanf.Koanf, prefix string) error {
	err := k.Load(env.ProviderWithValue(prefix, ".", func(rawKey, value string) (string, any) {
		if strings.HasSuffix(rawKey, envFileSuffix) {
			return "", nil
		}
		trimmed := strings.TrimPrefix(rawKey, prefix)
		key := strings.ToLower(strings.ReplaceAll(trimmed, envNestedDelimiter, "."))
		return key, value
	}), nil)
	if err != nil {
		return fmt.Errorf("config: load env: %w", err)
	}

	// Mounted *_FILE secrets override plain environment values.
	for _, entry := range os.Environ() {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		rawKey, filePath := entry[:eq], entry[eq+1:]
		if !strings.HasPrefix(rawKey, prefix) || !strings.HasSuffix(rawKey, envFileSuffix) || filePath == "" {
			continue
		}
		secretVal, readErr := readSecretFileSafe(filePath)
		if readErr != nil {
			return fmt.Errorf("config: read %s: %w", rawKey, readErr)
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(rawKey, prefix), envFileSuffix)
		koanfKey := strings.ToLower(strings.ReplaceAll(trimmed, envNestedDelimiter, "."))
		if setErr := k.Set(koanfKey, secretVal); setErr != nil {
			return fmt.Errorf("config: set %s: %w", koanfKey, setErr)
		}
	}
	return nil
}

func readSecretFileSafe(fullPath string) (string, error) {
	cleaned := filepath.Clean(fullPath)
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(base)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}
