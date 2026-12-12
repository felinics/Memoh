package pagination_test

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestCursorKeyConfigValidationAndRotation(t *testing.T) {
	t.Parallel()

	def := pagination.DefaultCursorKeyConfig()
	if def.EffectiveKeyID() != pagination.DefaultCursorKeyID || def.IsConfigured() {
		t.Fatalf("unexpected defaults: kid=%q configured=%v", def.EffectiveKeyID(), def.IsConfigured())
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultCursorKeyConfig().Validate() unexpected error: %v", err)
	}
	kr, err := def.BuildKeyring()
	if err != nil || kr != nil {
		t.Fatalf("unconfigured BuildKeyring() = (%v, %v), want (nil, nil)", kr, err)
	}
	sealer, err := def.BuildSealer()
	if err != nil || sealer != nil {
		t.Fatalf("unconfigured BuildSealer() = (%v, %v), want (nil, nil)", sealer, err)
	}

	// Non-dev with requireKey=true fails closed when empty.
	if valErr := def.ValidateEnv("production", false, true); valErr == nil || !strings.Contains(valErr.Error(), "encryption_key") {
		t.Fatalf("expected non-dev requireKey failure, got %v", valErr)
	}

	// PreviousKeys without active EncryptionKey fails.
	orphanPrev := pagination.CursorKeyConfig{
		PreviousKeys: map[string]config.Secret{
			"v0": config.NewSecret("prod-cursor-key-v0-minimum-32-bytes-ok!"),
		},
	}
	if valErr := orphanPrev.Validate(); valErr == nil {
		t.Fatal("expected PreviousKeys without EncryptionKey to fail Validate")
	}

	// Short active key fails.
	shortCfg := pagination.CursorKeyConfig{
		EncryptionKey: config.NewSecret("too-short"),
	}
	if valErr := shortCfg.Validate(); valErr == nil {
		t.Fatal("expected short EncryptionKey to fail Validate")
	}

	// Weak dev secret passes in dev, fails in non-dev.
	devCfg := pagination.CursorKeyConfig{
		EncryptionKey: config.NewSecret("dev-only-pagination-cursor-key-32b!"),
	}
	if valErr := devCfg.ValidateEnv("local", true, true); valErr != nil {
		t.Fatalf("expected dev secret to pass in local dev, got %v", valErr)
	}
	if valErr := devCfg.ValidateEnv("production", false, true); valErr == nil {
		t.Fatal("expected weak dev secret to fail in production")
	}

	// Previous key reusing active key_id fails.
	reuseKID := pagination.CursorKeyConfig{
		KeyID:         "v2",
		EncryptionKey: config.NewSecret("prod-cursor-key-v2-minimum-32-bytes-ok!"),
		PreviousKeys: map[string]config.Secret{
			"v2": config.NewSecret("prod-cursor-key-v1-minimum-32-bytes-ok!"),
		},
	}
	if valErr := reuseKID.Validate(); valErr == nil {
		t.Fatal("expected duplicate active key_id in PreviousKeys to fail")
	}

	// Duplicate trimmed previous key IDs fail.
	paddedV1 := " " + "v1" + " "
	dupTrim := pagination.CursorKeyConfig{
		KeyID:         "v2",
		EncryptionKey: config.NewSecret("prod-cursor-key-v2-minimum-32-bytes-ok!"),
		PreviousKeys: map[string]config.Secret{
			"v1":     config.NewSecret("prod-cursor-key-v1-minimum-32-bytes-ok!"),
			paddedV1: config.NewSecret("prod-cursor-key-v0-minimum-32-bytes-ok!"),
		},
	}
	if valErr := dupTrim.Validate(); valErr == nil {
		t.Fatal("expected duplicate trimmed key_id in PreviousKeys to fail")
	}

	// Weak previous key fails in non-dev.
	weakPrev := pagination.CursorKeyConfig{
		KeyID:         "v2",
		EncryptionKey: config.NewSecret("prod-cursor-key-v2-minimum-32-bytes-ok!"),
		PreviousKeys: map[string]config.Secret{
			"v1": config.NewSecret("dev-only-previous-pagination-key-32b!"),
		},
	}
	if valErr := weakPrev.ValidateEnv("production", false, true); valErr == nil {
		t.Fatal("expected weak previous key to fail in production")
	}

	// Valid rotated production config builds a working Sealer that opens v1 tokens under v2.
	v1Cfg := pagination.CursorKeyConfig{
		KeyID:         "v1",
		EncryptionKey: config.NewSecret("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c"),
	}
	v2Cfg := pagination.CursorKeyConfig{
		KeyID:         "v2",
		EncryptionKey: config.NewSecret("7d1a54127b222502f5b79b5fb0803061152a44f92b37e23c"),
		PreviousKeys: map[string]config.Secret{
			"v1": config.NewSecret("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c"),
		},
	}
	if valErr := v2Cfg.ValidateEnv("production", false, true); valErr != nil {
		t.Fatalf("v2Cfg.ValidateEnv(production): %v", valErr)
	}
	s1, err := v1Cfg.BuildSealer()
	if err != nil || s1 == nil {
		t.Fatalf("v1Cfg.BuildSealer: (%v, %v)", s1, err)
	}
	s2, err := v2Cfg.BuildSealer()
	if err != nil || s2 == nil {
		t.Fatalf("v2Cfg.BuildSealer: (%v, %v)", s2, err)
	}
	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")
	cur := pagination.TimeUUIDCursor(time.Date(2026, 12, 10, 12, 0, 0, 123456000, time.UTC), uuid.NewV7())
	cur.Dir = pagination.DirectionForward
	tok, err := s1.Seal(cur, scope)
	if err != nil {
		t.Fatalf("s1.Seal: %v", err)
	}
	opened, err := s2.Open(tok, scope)
	if err != nil || !opened.TimeParam().Equal(*cur.Time) || *opened.UUIDParam() != *cur.UUID {
		t.Fatalf("s2.Open(v1 token) = (%+v, %v)", opened, err)
	}

	// Verify configschema reflection works cleanly on CursorKeyConfig.
	doc, err := config.BuildJSONSchemaDocument("PaginationCursorKeyConfig", reflect.TypeFor[pagination.CursorKeyConfig]())
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument: %v", err)
	}
	if doc.Properties["encryption_key"] == nil || !doc.Properties["encryption_key"].WriteOnly {
		t.Fatalf("expected writeOnly encryption_key schema property, got %+v", doc.Properties["encryption_key"])
	}
}
