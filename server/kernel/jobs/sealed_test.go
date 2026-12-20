package jobs

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

type (
	sealedSecretPayload struct {
		OTP       kcrypto.Bearer `json:"otp"`
		MagicLink kcrypto.Bearer `json:"magic_link"`
		RawBlob   []byte         `json:"raw_blob,omitempty"`
	}

	safeSealedJobArgs struct {
		TenantID  uuid.UUID                    `json:"tenant_id"`
		CreatedAt time.Time                    `json:"created_at"`
		Secret    Sealed[sealedSecretPayload]  `json:"secret"`
		OptSecret *Sealed[sealedSecretPayload] `json:"opt_secret,omitzero"`
	}

	safeTaggedOpaqueJobArgs struct {
		Payload jsontext.Value `json:"payload,omitempty" jobs:"opaque" reason:"zero-PII CloudEvent payload inline cache"`
		Bytes   []byte         `json:"bytes,omitempty" jobs:"opaque" reason:"signed webhook body digest"`
		Meta    map[string]any `json:"meta,omitempty" jobs:"opaque" reason:"provider diagnostic map"`
		Dynamic any            `json:"dynamic,omitempty" jobs:"opaque" reason:"schema-free test fixture"`
	}

	rawBearerJobArgs struct {
		Token kcrypto.Bearer `json:"token"`
	}

	taggedBearerBypassArgs struct {
		Token kcrypto.Bearer `json:"token" jobs:"opaque" reason:"attempt to bypass bearer guard"`
	}

	nestedSecretJobArgs struct {
		Nested struct {
			APIKey config.Secret `json:"api_key"`
		} `json:"nested"`
	}

	unexportedBearerJobArgs struct {
		tok kcrypto.Bearer
	}

	untaggedBytesJobArgs struct {
		Raw []byte `json:"raw"`
	}

	untaggedJSONTextJobArgs struct {
		Payload jsontext.Value `json:"payload"`
	}

	untaggedAnyJobArgs struct {
		Extra any `json:"extra"`
	}

	untaggedMapAnyJobArgs struct {
		Extra map[string]any `json:"extra"`
	}

	opaqueMissingReasonJobArgs struct {
		Raw []byte `json:"raw" jobs:"opaque"`
	}

	opaqueBlankReasonJobArgs struct {
		Raw []byte `json:"raw" jobs:"opaque" reason:"   "`
	}

	reasonMissingOpaqueJobArgs struct {
		Raw []byte `json:"raw" reason:"forgot jobs tag"`
	}

	nestedSliceOpaqueJobArgs struct {
		Items []struct {
			Blob []byte `json:"blob"`
		} `json:"items"`
	}
)

func (safeSealedJobArgs) Kind() string          { return "test.safe_sealed" }
func (safeTaggedOpaqueJobArgs) Kind() string    { return "test.safe_tagged_opaque" }
func (rawBearerJobArgs) Kind() string           { return "test.raw_bearer" }
func (taggedBearerBypassArgs) Kind() string     { return "test.tagged_bearer" }
func (nestedSecretJobArgs) Kind() string        { return "test.nested_secret" }
func (unexportedBearerJobArgs) Kind() string    { return "test.unexported_bearer" }
func (untaggedBytesJobArgs) Kind() string       { return "test.untagged_bytes" }
func (untaggedJSONTextJobArgs) Kind() string    { return "test.untagged_jsontext" }
func (untaggedAnyJobArgs) Kind() string         { return "test.untagged_any" }
func (untaggedMapAnyJobArgs) Kind() string      { return "test.untagged_map_any" }
func (opaqueMissingReasonJobArgs) Kind() string { return "test.opaque_no_reason" }
func (opaqueBlankReasonJobArgs) Kind() string   { return "test.opaque_blank_reason" }
func (reasonMissingOpaqueJobArgs) Kind() string { return "test.reason_no_opaque" }
func (nestedSliceOpaqueJobArgs) Kind() string   { return "test.nested_slice_opaque" }

func defaultTestPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 3}
}

func (safeSealedJobArgs) InsertPolicy() InsertOpts          { return defaultTestPolicy() }
func (safeTaggedOpaqueJobArgs) InsertPolicy() InsertOpts    { return defaultTestPolicy() }
func (rawBearerJobArgs) InsertPolicy() InsertOpts           { return defaultTestPolicy() }
func (taggedBearerBypassArgs) InsertPolicy() InsertOpts     { return defaultTestPolicy() }
func (nestedSecretJobArgs) InsertPolicy() InsertOpts        { return defaultTestPolicy() }
func (unexportedBearerJobArgs) InsertPolicy() InsertOpts    { return defaultTestPolicy() }
func (untaggedBytesJobArgs) InsertPolicy() InsertOpts       { return defaultTestPolicy() }
func (untaggedJSONTextJobArgs) InsertPolicy() InsertOpts    { return defaultTestPolicy() }
func (untaggedAnyJobArgs) InsertPolicy() InsertOpts         { return defaultTestPolicy() }
func (untaggedMapAnyJobArgs) InsertPolicy() InsertOpts      { return defaultTestPolicy() }
func (opaqueMissingReasonJobArgs) InsertPolicy() InsertOpts { return defaultTestPolicy() }
func (opaqueBlankReasonJobArgs) InsertPolicy() InsertOpts   { return defaultTestPolicy() }
func (reasonMissingOpaqueJobArgs) InsertPolicy() InsertOpts { return defaultTestPolicy() }
func (nestedSliceOpaqueJobArgs) InsertPolicy() InsertOpts   { return defaultTestPolicy() }

func TestSealedRoundTripWithBearerAndKeyRotation(t *testing.T) {
	t.Parallel()

	krV1, err := kcrypto.NewKeyringFromSecret("k1", "primary-secret-v1", nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(v1): %v", err)
	}
	krV2, err := kcrypto.NewKeyringFromSecret("k2", "primary-secret-v2", map[string]string{"k1": "primary-secret-v1"})
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(v2): %v", err)
	}

	var empty Sealed[sealedSecretPayload]
	if !empty.IsZero() {
		t.Fatal("expected zero Sealed to report IsZero() == true")
	}
	if _, openErr := empty.Open(krV1, "aad"); openErr == nil {
		t.Fatal("expected Open on zero Sealed to fail")
	}

	secret := sealedSecretPayload{
		OTP:       kcrypto.NewBearer("918273"),
		MagicLink: kcrypto.NewBearer("https://app.example/verify?t=secret-token-xyz"),
		RawBlob:   []byte{1, 2, 3, 4},
	}
	aad := "tenant:tenant-42:kind:test.safe_sealed"

	sealed, err := Seal(krV1, secret, aad)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if sealed.IsZero() {
		t.Fatal("expected sealed value to report IsZero() == false")
	}
	if sealed.String() != "[SEALED]" || sealed.GoString() != "[SEALED]" {
		t.Fatalf("unexpected redaction strings: %q / %q", sealed.String(), sealed.GoString())
	}

	args := safeSealedJobArgs{
		TenantID:  uuid.NewV7(),
		CreatedAt: time.Now().UTC(),
		Secret:    sealed,
	}
	wireJSON, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("json.Marshal(safeSealedJobArgs) failed: %v", err)
	}
	if strings.Contains(string(wireJSON), "918273") || strings.Contains(string(wireJSON), "secret-token-xyz") {
		t.Fatalf("sealed JSON leaked plaintext credentials: %s", wireJSON)
	}
	if !strings.Contains(string(wireJSON), `"kid":"k1"`) || !strings.Contains(string(wireJSON), `"v":1`) {
		t.Fatalf("expected versioned envelope in JSON, got %s", wireJSON)
	}

	var decoded safeSealedJobArgs
	if err = json.Unmarshal(wireJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(safeSealedJobArgs) failed: %v", err)
	}

	// Open with rotated keyring v2 (which retains k1 in previous) succeeds and restores Bearer values.
	opened, err := decoded.Secret.Open(krV2, aad)
	if err != nil {
		t.Fatalf("Open with rotated keyring failed: %v", err)
	}
	if opened.OTP.Reveal() != "918273" || opened.MagicLink.Reveal() != "https://app.example/verify?t=secret-token-xyz" {
		t.Fatalf("unexpected opened Bearer values: otp=%q link=%q", opened.OTP.Reveal(), opened.MagicLink.Reveal())
	}
	if len(opened.RawBlob) != 4 || opened.RawBlob[3] != 4 {
		t.Fatalf("unexpected opened RawBlob: %v", opened.RawBlob)
	}

	// Wrong AAD must fail decryption.
	if _, openErr := decoded.Secret.Open(krV2, "tenant:wrong-tenant"); openErr == nil {
		t.Fatal("expected Open with mismatched AAD to fail")
	}

	// Nil keyring must fail both Seal and Open.
	if _, sealErr := Seal(nil, secret, aad); sealErr == nil {
		t.Fatal("expected Seal(nil) to fail")
	}
	if _, openErr := decoded.Secret.Open(nil, aad); openErr == nil {
		t.Fatal("expected Open(nil) to fail")
	}
}

func TestRegisterTaskReflectionGuard(t *testing.T) {
	t.Parallel()

	t.Run("accepts_sealed_and_properly_tagged_opaque_fields", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		reg.DefineQueue(QueueDefault, 4)
		RegisterTask(reg, TaskSpec[safeSealedJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test sealed job"},
			Handle:   func(context.Context, Job[safeSealedJobArgs]) error { return nil },
		})
		RegisterTask(reg, TaskSpec[safeTaggedOpaqueJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test tagged opaque job"},
			Handle:   func(context.Context, Job[safeTaggedOpaqueJobArgs]) error { return nil },
		})
		if err := reg.Validate(10 * time.Minute); err != nil {
			t.Fatalf("expected safe sealed and tagged opaque args to pass Validate, got: %v", err)
		}
	})

	assertRejected := func(t *testing.T, name, wantSub string, register func(reg *Registry)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := NewRegistry()
			reg.DefineQueue(QueueDefault, 4)
			register(reg)
			err := reg.Validate(10 * time.Minute)
			if err == nil {
				t.Fatalf("%s: expected Registry.Validate to reject unsafe JobArgs type", name)
			}
			if !strings.Contains(err.Error(), wantSub) {
				t.Fatalf("%s: error %q does not contain %q", name, err.Error(), wantSub)
			}
		})
	}

	assertRejected(t, "raw_bearer", "crypto.Bearer", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[rawBearerJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[rawBearerJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "tagged_bearer_cannot_bypass", "crypto.Bearer", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[taggedBearerBypassArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[taggedBearerBypassArgs]) error { return nil },
		})
	})
	assertRejected(t, "nested_config_secret", "config.Secret", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[nestedSecretJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[nestedSecretJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "unexported_bearer", "crypto.Bearer", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[unexportedBearerJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle: func(_ context.Context, job Job[unexportedBearerJobArgs]) error {
				_ = job.Args.tok.IsEmpty()
				return nil
			},
		})
	})
	assertRejected(t, "untagged_bytes", "opaque type []uint8", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[untaggedBytesJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[untaggedBytesJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "untagged_jsontext_value", "jsontext.Value", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[untaggedJSONTextJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[untaggedJSONTextJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "untagged_any", "opaque type any", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[untaggedAnyJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[untaggedAnyJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "untagged_map_string_any", "map[string]any", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[untaggedMapAnyJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[untaggedMapAnyJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "opaque_tag_missing_reason", "opaque", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[opaqueMissingReasonJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[opaqueMissingReasonJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "opaque_tag_blank_reason", "opaque", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[opaqueBlankReasonJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[opaqueBlankReasonJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "reason_tag_missing_opaque", "opaque", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[reasonMissingOpaqueJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[reasonMissingOpaqueJobArgs]) error { return nil },
		})
	})
	assertRejected(t, "nested_slice_struct_untagged_bytes", "Items[].Blob", func(reg *Registry) {
		RegisterTask(reg, TaskSpec[nestedSliceOpaqueJobArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[nestedSliceOpaqueJobArgs]) error { return nil },
		})
	})
}
