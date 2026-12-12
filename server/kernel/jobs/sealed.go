package jobs

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	sealedJobPurpose      = "jobs.sealed.v1"
	sealedRedactedLiteral = "[SEALED]"
	jobsTagName           = "jobs"
	jobsTagOpaque         = "opaque"
	reasonTagName         = "reason"
)

var (
	bearerReflectType      = reflect.TypeFor[kcrypto.Bearer]()
	secretReflectType      = reflect.TypeFor[config.Secret]()
	timeReflectType        = reflect.TypeFor[time.Time]()
	sealedIfaceReflectType = reflect.TypeFor[sealedMarker]()
)

type sealedMarker interface {
	isJobsSealed()
}

// Sealed wraps a typed payload encrypted at rest inside River job arguments using AES-256-GCM.
// Structs inside Sealed[T] may safely contain crypto.Bearer credentials and raw byte payloads;
// Seal reveals Bearer values exclusively into the encrypted ciphertext, and Open decrypts and
// restores them back into Bearer values.
type Sealed[T any] struct {
	env kcrypto.SealedEnvelope
}

// Seal marshals v (explicitly revealing any nested crypto.Bearer values) and encrypts the JSON
// payload under kr with authenticated associated data aad.
func Seal[T any](kr *kcrypto.Keyring, v T, aad string) (Sealed[T], error) {
	if kr == nil {
		return Sealed[T]{}, errors.New("jobs: Seal requires a non-nil Keyring")
	}
	plaintext, err := json.Marshal(v, json.WithMarshalers(kcrypto.RevealBearerMarshaler()))
	if err != nil {
		return Sealed[T]{}, fmt.Errorf("jobs: marshal sealed payload: %w", err)
	}
	env, err := kr.Encrypt(sealedJobPurpose, plaintext, aad)
	if err != nil {
		return Sealed[T]{}, fmt.Errorf("jobs: encrypt sealed payload: %w", err)
	}
	return Sealed[T]{env: env}, nil
}

// Open decrypts the sealed envelope under kr with authenticated associated data aad and decodes
// the JSON payload back into T (restoring any nested crypto.Bearer values).
func (s Sealed[T]) Open(kr *kcrypto.Keyring, aad string) (T, error) {
	var out T
	if kr == nil {
		return out, errors.New("jobs: Open requires a non-nil Keyring")
	}
	if s.IsZero() {
		return out, errors.New("jobs: cannot Open empty Sealed payload")
	}
	plaintext, err := kr.Decrypt(sealedJobPurpose, s.env, aad)
	if err != nil {
		return out, fmt.Errorf("jobs: decrypt sealed payload: %w", err)
	}
	if err := json.Unmarshal(plaintext, &out, json.WithUnmarshalers(kcrypto.BearerUnmarshaler())); err != nil {
		return out, fmt.Errorf("jobs: unmarshal sealed payload: %w", err)
	}
	return out, nil
}

// IsZero reports whether the Sealed value has not been populated by Seal or JSON decoding.
func (s Sealed[T]) IsZero() bool {
	return s.env.IsZero()
}

// MarshalJSONTo encodes the underlying versioned crypto.SealedEnvelope as JSON.
func (s Sealed[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, s.env)
}

// UnmarshalJSONFrom decodes a versioned crypto.SealedEnvelope from JSON.
func (s *Sealed[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var env kcrypto.SealedEnvelope
	if err := json.UnmarshalDecode(dec, &env); err != nil {
		return err
	}
	s.env = env
	return nil
}

// String implements fmt.Stringer without printing raw envelope contents.
func (Sealed[T]) String() string {
	return sealedRedactedLiteral
}

// GoString implements fmt.GoStringer without printing raw envelope contents.
func (Sealed[T]) GoString() string {
	return sealedRedactedLiteral
}

// LogValue implements slog.LogValuer without logging raw envelope contents.
func (Sealed[T]) LogValue() slog.Value {
	return slog.StringValue(sealedRedactedLiteral)
}

func (Sealed[T]) isJobsSealed() {}

func validateJobArgsType(t reflect.Type) error {
	if t == nil {
		return errors.New("job args type must not be nil")
	}
	return validateArgReflectType(t, "", false, make(map[reflect.Type]bool))
}

func validateArgReflectType(t reflect.Type, path string, allowOpaque bool, visited map[reflect.Type]bool) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if isSealedReflectType(t) || t == timeReflectType {
		return nil
	}
	if err := checkForbiddenSecretType(t, path); err != nil {
		return err
	}
	if label, opaque := classifyOpaqueReflectType(t); opaque {
		if allowOpaque {
			return nil
		}
		return fmt.Errorf(
			"field %s uses opaque type %s without both tags jobs:%q and non-empty reason:\"...\"",
			formatFieldPath(path),
			label,
			jobsTagOpaque,
		)
	}
	return validateCompositeReflectType(t, path, visited)
}

func validateCompositeReflectType(t reflect.Type, path string, visited map[reflect.Type]bool) error {
	switch t.Kind() {
	case reflect.Struct:
		return validateStructReflectType(t, path, visited)
	case reflect.Slice, reflect.Array:
		return validateArgReflectType(t.Elem(), path+"[]", false, visited)
	case reflect.Map:
		if err := validateArgReflectType(t.Key(), path+"<key>", false, visited); err != nil {
			return err
		}
		return validateArgReflectType(t.Elem(), path+"<value>", false, visited)
	default:
		return nil
	}
}

func validateStructReflectType(t reflect.Type, path string, visited map[reflect.Type]bool) error {
	if visited[t] {
		return nil
	}
	visited[t] = true
	defer delete(visited, t)

	for field := range t.Fields() {
		fieldPath := joinFieldPath(path, field.Name)
		if !field.IsExported() && !field.Anonymous {
			if err := validateUnexportedSecretOnly(field.Type, fieldPath, visited); err != nil {
				return err
			}
			continue
		}
		if err := validateArgReflectType(field.Type, fieldPath, hasValidOpaqueTag(field), visited); err != nil {
			return err
		}
	}
	return nil
}

func validateUnexportedSecretOnly(t reflect.Type, path string, visited map[reflect.Type]bool) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if isSealedReflectType(t) || t == timeReflectType {
		return nil
	}
	if err := checkForbiddenSecretType(t, path); err != nil {
		return err
	}
	switch t.Kind() {
	case reflect.Struct:
		if visited[t] {
			return nil
		}
		visited[t] = true
		defer delete(visited, t)
		for f := range t.Fields() {
			if err := validateUnexportedSecretOnly(f.Type, joinFieldPath(path, f.Name), visited); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		return validateUnexportedSecretOnly(t.Elem(), path+"[]", visited)
	case reflect.Map:
		if err := validateUnexportedSecretOnly(t.Key(), path+"<key>", visited); err != nil {
			return err
		}
		return validateUnexportedSecretOnly(t.Elem(), path+"<value>", visited)
	default:
	}
	return nil
}

func checkForbiddenSecretType(t reflect.Type, path string) error {
	if t == bearerReflectType {
		return fmt.Errorf("field %s uses forbidden crypto.Bearer outside jobs.Sealed[T]", formatFieldPath(path))
	}
	if t == secretReflectType {
		return fmt.Errorf("field %s uses forbidden config.Secret outside jobs.Sealed[T]", formatFieldPath(path))
	}
	return nil
}

func isSealedReflectType(t reflect.Type) bool {
	return t.Implements(sealedIfaceReflectType) || reflect.PointerTo(t).Implements(sealedIfaceReflectType)
}

func classifyOpaqueReflectType(t reflect.Type) (string, bool) {
	if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		return t.String(), true
	}
	if t.Kind() == reflect.Interface && t.NumMethod() == 0 {
		return "any", true
	}
	if t.Kind() == reflect.Map &&
		t.Key().Kind() == reflect.String &&
		t.Elem().Kind() == reflect.Interface &&
		t.Elem().NumMethod() == 0 {
		return "map[string]any", true
	}
	return "", false
}

func hasValidOpaqueTag(field reflect.StructField) bool {
	if strings.TrimSpace(field.Tag.Get(reasonTagName)) == "" {
		return false
	}
	tag := strings.TrimSpace(field.Tag.Get(jobsTagName))
	if tag == "" {
		return false
	}
	return slices.Contains(strings.Split(tag, ","), jobsTagOpaque)
}

func joinFieldPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func formatFieldPath(path string) string {
	if path == "" {
		return "<root>"
	}
	return path
}
