package crypto_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestBearerRedactionAndFailClosedSerialization(t *testing.T) {
	t.Parallel()

	rawSecret := "tok_live_super_secret_987654"
	b := kcrypto.NewBearer(rawSecret)

	if b.IsEmpty() {
		t.Fatal("expected non-empty Bearer")
	}
	if !kcrypto.NewBearer("").IsEmpty() {
		t.Fatal("expected empty Bearer to report IsEmpty() == true")
	}
	if b.Reveal() != rawSecret {
		t.Fatalf("Reveal() = %q, want %q", b.Reveal(), rawSecret)
	}
	if got := b.String(); got != "[BEARER]" {
		t.Fatalf("String() = %q, want [BEARER]", got)
	}
	if got := fmt.Sprintf("%s %v %#v", b, b, b); strings.Contains(got, rawSecret) {
		t.Fatalf("formatted Bearer leaked plaintext: %q", got)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.InfoContext(t.Context(), "bearer_check", slog.Any("token", b))
	if strings.Contains(logBuf.String(), rawSecret) || !strings.Contains(logBuf.String(), "[BEARER]") {
		t.Fatalf("slog output leaked or failed to redact Bearer: %s", logBuf.String())
	}

	// Plain json.Marshal must fail with ErrBearerNotSerializable.
	type envelope struct {
		Token kcrypto.Bearer `json:"token"`
	}
	if _, err := json.Marshal(b); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("plain json.Marshal(Bearer) err = %v, want ErrBearerNotSerializable", err)
	}
	if _, err := json.Marshal(envelope{Token: b}); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("plain json.Marshal(struct{Bearer}) err = %v, want ErrBearerNotSerializable", err)
	}
	if _, err := b.MarshalText(); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("MarshalText() err = %v, want ErrBearerNotSerializable", err)
	}

	// Plain json.Unmarshal and UnmarshalText must also fail closed.
	var decoded kcrypto.Bearer
	if err := json.Unmarshal([]byte(`"sneaky"`), &decoded); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("plain json.Unmarshal(Bearer) err = %v, want ErrBearerNotSerializable", err)
	}
	if err := decoded.UnmarshalText([]byte("sneaky")); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("UnmarshalText() err = %v, want ErrBearerNotSerializable", err)
	}
}

func TestBearerExplicitMarshalerAndUnmarshalerRoundTrip(t *testing.T) {
	t.Parallel()

	type payload struct {
		OTP      kcrypto.Bearer            `json:"otp"`
		Optional *kcrypto.Bearer           `json:"optional,omitzero"`
		Empty    kcrypto.Bearer            `json:"empty"`
		List     []kcrypto.Bearer          `json:"list"`
		ByKey    map[string]kcrypto.Bearer `json:"by_key"`
	}

	opt := kcrypto.NewBearer("opt-token")
	in := payload{
		OTP:      kcrypto.NewBearer("482910"),
		Optional: &opt,
		Empty:    kcrypto.NewBearer(""),
		List:     []kcrypto.Bearer{kcrypto.NewBearer("a"), kcrypto.NewBearer("b")},
		ByKey:    map[string]kcrypto.Bearer{"k1": kcrypto.NewBearer("v1")},
	}

	raw, err := json.Marshal(in, json.WithMarshalers(kcrypto.RevealBearerMarshaler()))
	if err != nil {
		t.Fatalf("json.Marshal with RevealBearerMarshaler failed: %v", err)
	}
	if !strings.Contains(string(raw), `"482910"`) || !strings.Contains(string(raw), `"opt-token"`) {
		t.Fatalf("expected revealed tokens in marshaled JSON, got %s", raw)
	}

	// Plain unmarshal of the revealed JSON must still fail closed.
	var blocked payload
	if err := json.Unmarshal(raw, &blocked); !errors.Is(err, kcrypto.ErrBearerNotSerializable) {
		t.Fatalf("plain json.Unmarshal(struct{Bearer}) err = %v, want ErrBearerNotSerializable", err)
	}

	var out payload
	if err := json.Unmarshal(raw, &out, json.WithUnmarshalers(kcrypto.BearerUnmarshaler())); err != nil {
		t.Fatalf("json.Unmarshal with BearerUnmarshaler failed: %v", err)
	}
	if out.OTP.Reveal() != "482910" {
		t.Fatalf("OTP = %q, want 482910", out.OTP.Reveal())
	}
	if out.Optional == nil || out.Optional.Reveal() != "opt-token" {
		t.Fatalf("Optional = %v, want opt-token", out.Optional)
	}
	if !out.Empty.IsEmpty() {
		t.Fatalf("expected Empty Bearer to remain empty, got %q", out.Empty.Reveal())
	}
	if len(out.List) != 2 || out.List[0].Reveal() != "a" || out.List[1].Reveal() != "b" {
		t.Fatalf("unexpected List round-trip: %d items", len(out.List))
	}
	if out.ByKey["k1"].Reveal() != "v1" {
		t.Fatalf("ByKey[k1] = %q, want v1", out.ByKey["k1"].Reveal())
	}

	// Null and non-string JSON handling with BearerUnmarshaler.
	var nullB kcrypto.Bearer
	if err := json.Unmarshal([]byte(`null`), &nullB, json.WithUnmarshalers(kcrypto.BearerUnmarshaler())); err != nil || !nullB.IsEmpty() {
		t.Fatalf("unmarshal null into Bearer: err=%v empty=%v", err, nullB.IsEmpty())
	}
	var badB kcrypto.Bearer
	if err := json.Unmarshal([]byte(`12345`), &badB, json.WithUnmarshalers(kcrypto.BearerUnmarshaler())); err == nil {
		t.Fatal("expected error unmarshaling number into Bearer")
	}
}
