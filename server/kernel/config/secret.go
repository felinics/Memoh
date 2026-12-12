package config

import (
	"log/slog"
)

const redactedLiteral = "[REDACTED]"

// Secret wraps sensitive credentials so accidental formatting, logging, or JSON marshaling always emits "[REDACTED]".
type Secret struct {
	val string
}

// NewSecret constructs a Secret from a plaintext credential string.
func NewSecret(val string) Secret {
	return Secret{val: val}
}

// ExposeSecret intentionally returns the raw secret value for outbound driver initialization.
func (s Secret) ExposeSecret() string {
	return s.val
}

// IsEmpty reports whether the underlying secret is empty.
func (s Secret) IsEmpty() bool {
	return s.val == ""
}

// String implements fmt.Stringer.
func (s Secret) String() string {
	return redactedLiteral
}

// GoString implements fmt.GoStringer.
func (s Secret) GoString() string {
	return redactedLiteral
}

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(redactedLiteral)
}

// MarshalText implements encoding.TextMarshaler (covers encoding/json v1 & v2).
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(redactedLiteral), nil
}

// AppendText implements encoding.TextAppender.
func (s Secret) AppendText(b []byte) ([]byte, error) {
	return append(b, redactedLiteral...), nil
}

// UnmarshalText populates Secret during config decoding.
func (s *Secret) UnmarshalText(text []byte) error {
	s.val = string(text)
	return nil
}
