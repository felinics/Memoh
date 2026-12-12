package crypto

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
)

const bearerRedactedLiteral = "[BEARER]"

// ErrBearerNotSerializable is returned whenever a Bearer value is marshaled or unmarshaled
// through unguarded JSON or text encoders without explicit RevealBearerMarshaler / BearerUnmarshaler options.
var ErrBearerNotSerializable = errors.New("crypto: Bearer is not directly serializable; wrap in jobs.Sealed[T] or pass explicit marshaler options")

// Bearer wraps a short-lived secret or bearer credential (such as an OTP, verification token, or webhook token)
// so accidental logging, formatting, or plain JSON/text serialization fails closed rather than leaking plaintext.
type Bearer struct {
	v string
}

// NewBearer constructs a Bearer wrapping the sensitive plaintext string s.
func NewBearer(s string) Bearer {
	return Bearer{v: s}
}

// RevealBearerMarshaler returns an encoding/json/v2 marshaler that serializes Bearer values as
// their underlying plaintext JSON strings. Pass it explicitly to json.Marshal only inside trusted
// encryption boundaries such as jobs.Seal.
func RevealBearerMarshaler() *json.Marshalers {
	return json.MarshalToFunc(func(enc *jsontext.Encoder, b Bearer) error {
		return enc.WriteToken(jsontext.String(b.v))
	})
}

// BearerUnmarshaler returns an encoding/json/v2 unmarshaler that decodes JSON strings back into
// Bearer values. Pass it explicitly to json.Unmarshal only inside trusted decryption boundaries
// such as jobs.Sealed.Open.
func BearerUnmarshaler() *json.Unmarshalers {
	return json.UnmarshalFromFunc(func(dec *jsontext.Decoder, b *Bearer) error {
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if tok.Kind() == 'n' {
			*b = Bearer{}
			return nil
		}
		if tok.Kind() != '"' {
			return fmt.Errorf("crypto: cannot unmarshal JSON %s into Bearer", tok.Kind())
		}
		*b = Bearer{v: tok.String()}
		return nil
	})
}

// Reveal intentionally returns the underlying plaintext credential string.
func (b Bearer) Reveal() string {
	return b.v
}

// IsEmpty reports whether the wrapped credential string is empty.
func (b Bearer) IsEmpty() bool {
	return b.v == ""
}

// MarshalJSONTo always fails closed with ErrBearerNotSerializable so Bearer cannot accidentally be
// encoded into River job arguments, HTTP responses, or audit payloads.
func (Bearer) MarshalJSONTo(*jsontext.Encoder) error {
	return ErrBearerNotSerializable
}

// MarshalText always fails closed with ErrBearerNotSerializable for text-based encoders.
func (Bearer) MarshalText() ([]byte, error) {
	return nil, ErrBearerNotSerializable
}

// UnmarshalText always fails closed with ErrBearerNotSerializable for plain JSON and text decoders
// so untrusted input cannot silently construct a Bearer without BearerUnmarshaler.
func (*Bearer) UnmarshalText([]byte) error {
	return ErrBearerNotSerializable
}

// String implements fmt.Stringer without revealing the underlying credential.
func (Bearer) String() string {
	return bearerRedactedLiteral
}

// GoString implements fmt.GoStringer without revealing the underlying credential.
func (Bearer) GoString() string {
	return bearerRedactedLiteral
}

// LogValue implements slog.LogValuer without revealing the underlying credential.
func (Bearer) LogValue() slog.Value {
	return slog.StringValue(bearerRedactedLiteral)
}
