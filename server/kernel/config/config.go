// Package config loads layered YAML/env/secret-file configuration and emits Draft 2020-12 JSON schemas.
package config

import (
	"errors"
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
	return loadConfig(defaults, yamlPaths, envPrefix, nil)
}

// LoadTopLevelKeys behaves like Load while restricting decoding to the listed top-level keys.
// Unknown keys inside the selected sections are still rejected strictly via ErrorUnused,
// allowing narrow maintenance subcommands to read a shared deployment YAML without requiring
// unrelated runtime sections.
func LoadTopLevelKeys[T Validator](defaults T, yamlPaths []string, envPrefix string, allowedTopKeys ...string) (T, error) {
	return loadConfig(defaults, yamlPaths, envPrefix, allowedTopKeys)
}

func loadConfig[T Validator](defaults T, yamlPaths []string, envPrefix string, allowedTopKeys []string) (T, error) {
	var zero T
	k, envKeys, err := loadRawSources(yamlPaths, envPrefix)
	if err != nil {
		return zero, err
	}
	source, err := filterTopLevelKeys(k, allowedTopKeys)
	if err != nil {
		return zero, err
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
	if err := source.UnmarshalWithConf("", &out, koanf.UnmarshalConf{
		Tag:           tagJSON,
		DecoderConfig: decCfg,
	}); err != nil {
		if len(allowedTopKeys) == 0 && isUnusedK8sDecodeErr[T](err, envKeys) {
			return zero, fmt.Errorf("config: decode: %w (hint: set enableServiceLinks: false on Kubernetes Pods so auto-injected %s* service variables do not collide with config keys)", err, envPrefix)
		}
		return zero, fmt.Errorf("config: decode: %w", err)
	}

	if err := out.Validate(); err != nil {
		return zero, fmt.Errorf("config: validate: %w", err)
	}
	return out, nil
}

func loadRawSources(yamlPaths []string, envPrefix string) (*koanf.Koanf, map[string]struct{}, error) {
	k := koanf.New(".")
	for _, p := range yamlPaths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if err := k.Load(file.Provider(trimmed), yaml.Parser()); err != nil {
			return nil, nil, fmt.Errorf("config: load yaml %q: %w", trimmed, err)
		}
	}
	if envPrefix == "" {
		return k, nil, nil
	}
	envKeys, err := loadEnvAndFiles(k, envPrefix)
	if err != nil {
		return nil, nil, err
	}
	return k, envKeys, nil
}

func filterTopLevelKeys(k *koanf.Koanf, allowedTopKeys []string) (*koanf.Koanf, error) {
	if len(allowedTopKeys) == 0 {
		return k, nil
	}
	filtered := koanf.New(".")
	for _, key := range allowedTopKeys {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" || !k.Exists(trimmed) {
			continue
		}
		if err := filtered.Set(trimmed, k.Get(trimmed)); err != nil {
			return nil, fmt.Errorf("config: select %q: %w", trimmed, err)
		}
	}
	return filtered, nil
}

func isUnusedK8sDecodeErr[T any](err error, envKeys map[string]struct{}) bool {
	_, isDecodeErr := errors.AsType[*mapstructure.DecodeError](err)
	return isDecodeErr && hasUnusedK8sServiceLinkEnv[T](envKeys)
}

func loadEnvAndFiles(k *koanf.Koanf, prefix string) (map[string]struct{}, error) {
	envKeys := make(map[string]struct{})
	err := k.Load(env.ProviderWithValue(prefix, ".", func(rawKey, value string) (string, any) {
		if strings.HasSuffix(rawKey, envFileSuffix) {
			return "", nil
		}
		trimmed := strings.TrimPrefix(rawKey, prefix)
		key := strings.ToLower(strings.ReplaceAll(trimmed, envNestedDelimiter, "."))
		envKeys[key] = struct{}{}
		return key, value
	}), nil)
	if err != nil {
		return nil, fmt.Errorf("config: load env: %w", err)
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
			return nil, fmt.Errorf("config: read %s: %w", rawKey, readErr)
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(rawKey, prefix), envFileSuffix)
		koanfKey := strings.ToLower(strings.ReplaceAll(trimmed, envNestedDelimiter, "."))
		if setErr := k.Set(koanfKey, secretVal); setErr != nil {
			return nil, fmt.Errorf("config: set %s: %w", koanfKey, setErr)
		}
		envKeys[koanfKey] = struct{}{}
	}
	return envKeys, nil
}

// hasUnusedK8sServiceLinkEnv probes candidate Kubernetes service-link env keys
// against T without ErrorUnused because mapstructure returns before populating
// Metadata.Unused when ErrorUnused is enabled.
func hasUnusedK8sServiceLinkEnv[T any](envKeys map[string]struct{}) bool {
	for key := range envKeys {
		if !isK8sServiceLinkKey(key) {
			continue
		}
		var (
			probe T
			md    mapstructure.Metadata
		)
		dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
			Result:           &probe,
			Metadata:         &md,
			TagName:          tagJSON,
			Squash:           true,
			WeaklyTypedInput: true,
		})
		if err != nil {
			continue
		}
		if err := dec.Decode(map[string]any{key: ""}); err == nil && len(md.Unused) > 0 {
			return true
		}
	}
	return false
}

func isK8sServiceLinkKey(key string) bool {
	if strings.Contains(key, ".") {
		return false
	}
	return key == "service_host" ||
		strings.HasSuffix(key, "_service_host") ||
		key == "service_port" ||
		strings.HasSuffix(key, "_service_port") ||
		strings.HasPrefix(key, "service_port_") ||
		strings.Contains(key, "_service_port_")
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
