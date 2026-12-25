// Package domain projects session state and validates commits, provider settings and credentials.
package domain

import (
	"encoding/json/v2"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	providerKeyringPurpose = "llmrequests.provider.credential.v1"
	secretEnvelopeVersion1 = 1
	maxAPIKeyLen           = 4096
	minHintRevealRunes     = 8
	hintSuffixRunes        = 4
	shortSecretHint        = "****"
	secretHintPrefix       = "..."
)

type secretEnvelopeV1 struct {
	Version uint8        `json:"version"`
	Kind    llm.AuthMode `json:"kind"`
	APIKey  string       `json:"api_key,omitzero"`
}

// ValidateAPIKey checks control characters and length bounds on a candidate API key,
// returning the trimmed value (or "" when blank).
func ValidateAPIKey(secret crypto.Bearer) (string, error) {
	plain := secret.Reveal()
	if strings.ContainsFunc(plain, unicode.IsControl) {
		return "", apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid api_key",
			"api_key",
			apperr.ViolationInvalidFormat,
			"api_key contains control characters or exceeds maximum length",
		)
	}
	raw := strings.TrimSpace(plain)
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxAPIKeyLen {
		return "", apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid api_key",
			"api_key",
			apperr.ViolationInvalidFormat,
			"api_key contains control characters or exceeds maximum length",
		)
	}
	return raw, nil
}

// EncryptProviderSecret seals a versioned API-key credential payload using keyring under
// a tenant+provider AAD binding and encodes the outer SealedEnvelope as JSON bytes.
func EncryptProviderSecret(
	keyring *crypto.Keyring,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	secret crypto.Bearer,
) ([]byte, string, error) {
	raw, err := ValidateAPIKey(secret)
	if err != nil || raw == "" {
		return nil, "", err
	}
	if keyring == nil {
		return nil, "", apperr.New(
			apperr.KindInternal,
			llm.CodeEncryptionUnavailable,
			"LLM provider secret encryption key is not configured",
		)
	}
	payload, err := json.Marshal(secretEnvelopeV1{
		Version: secretEnvelopeVersion1,
		Kind:    llm.AuthModeAPIKey,
		APIKey:  raw,
	})
	if err != nil {
		return nil, "", apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode LLM provider credential")
	}
	env, err := keyring.Encrypt(providerKeyringPurpose, payload, providerSecretAAD(tenantID, providerID))
	if err != nil {
		return nil, "", apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encrypt LLM provider secret")
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return nil, "", apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode encrypted LLM provider secret")
	}
	return encoded, FormatSecretHint(raw), nil
}

// DecryptProviderSecret opens an encrypted SealedEnvelope bound to (tenantID, providerID)
// and strictly validates its inner versioned credential payload.
func DecryptProviderSecret(
	keyring *crypto.Keyring,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	ciphertext []byte,
) (crypto.Bearer, error) {
	if len(ciphertext) == 0 {
		return crypto.Bearer{}, apperr.New(
			apperr.KindPrecondition,
			llm.CodeMissingSecret,
			"LLM provider does not have an API key configured",
		)
	}
	if keyring == nil {
		return crypto.Bearer{}, apperr.New(
			apperr.KindInternal,
			llm.CodeEncryptionUnavailable,
			"LLM provider secret encryption key is not configured",
		)
	}
	var env crypto.SealedEnvelope
	if err := json.Unmarshal(ciphertext, &env); err != nil || env.IsZero() {
		return crypto.Bearer{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid encrypted LLM provider secret")
	}
	plaintext, err := keyring.Decrypt(providerKeyringPurpose, env, providerSecretAAD(tenantID, providerID))
	if err != nil {
		return crypto.Bearer{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to decrypt LLM provider secret")
	}
	var cred secretEnvelopeV1
	if unmarshalErr := json.Unmarshal(plaintext, &cred, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return crypto.Bearer{}, apperr.Wrap(unmarshalErr, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored LLM provider credential payload")
	}
	if cred.Version != secretEnvelopeVersion1 {
		return crypto.Bearer{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported stored LLM provider credential version")
	}
	if cred.Kind == llm.AuthModeOAuth {
		return crypto.Bearer{}, apperr.New(apperr.KindPrecondition, llm.CodeAuthUnsupported, "OAuth provider authentication is not yet supported")
	}
	if cred.Kind != llm.AuthModeAPIKey {
		return crypto.Bearer{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported stored LLM provider credential kind")
	}
	key, err := ValidateAPIKey(crypto.NewBearer(cred.APIKey))
	if err != nil || key == "" {
		return crypto.Bearer{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "stored LLM provider API key is malformed")
	}
	return crypto.NewBearer(key), nil
}

// FormatSecretHint produces a safe redacted display hint from a raw API key without exposing prefix tokens.
func FormatSecretHint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) < minHintRevealRunes {
		return shortSecretHint
	}
	return secretHintPrefix + string(runes[len(runes)-hintSuffixRunes:])
}

// ValidateDisplayName trims and checks provider display_name constraints.
func ValidateDisplayName(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"display_name contains invalid control characters",
			"display_name",
			apperr.ViolationInvalidFormat,
			"display_name must not contain control characters",
		)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"display_name is required",
			"display_name",
			apperr.ViolationRequired,
			"display_name is required",
		)
	}
	if utf8.RuneCountInString(trimmed) > maxDisplayNameLen {
		return "", apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"display_name exceeds maximum length",
			"display_name",
			apperr.ViolationMaxLength,
			"display_name must be at most 120 characters",
		)
	}
	return trimmed, nil
}

func providerSecretAAD(tenantID uuid.UUID, providerID llm.ProviderID) string {
	return tenantID.String() + "\x00" + providerID.UUID().String()
}
