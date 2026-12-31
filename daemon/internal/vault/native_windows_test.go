package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

func TestWindowsPurgeLegacyTargetAbsentAndValidation(t *testing.T) {
	ctx := t.Context()
	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)

	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256([]byte("memoh.workspace.v1\x00" + origin + "\x00" + workspace))
	wantName := "ai.memoh.client.workspace:" + hex.EncodeToString(wantSum[:])
	if got := windowsTargetName(key); got != wantName {
		t.Fatalf("windowsTargetName() = %q, want %q", got, wantName)
	}

	if dir, dirErr := FileDirectory(); dir != "" || dirErr != nil {
		t.Fatalf("FileDirectory() on Windows = (%q, %v); want (\"\", nil)", dir, dirErr)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if res, cancelErr := PurgeLegacyTarget(canceled, origin, workspace); res.Removed || !errors.Is(cancelErr, ErrUnavailable) {
		t.Fatalf("PurgeLegacyTarget(canceled) = (%+v, %v); want (false, ErrUnavailable)", res, cancelErr)
	}

	if res, badErr := purgeLegacyKey(ctx, "not-a-hex64-key"); res.Removed || !errors.Is(badErr, ErrInvalid) {
		t.Fatalf("purgeLegacyKey(invalid) = (%+v, %v); want (false, ErrInvalid)", res, badErr)
	}
}
