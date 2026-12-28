package release

import (
	"os"
	"testing"
)

func TestWindowsHandoffProtectsVerifiedImage(t *testing.T) {
	root := installPath(t)
	publish(t, signingKey(t), 7, "verified")
	active, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	core, _, err := OpenLocal(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = core.Close() }()
	if err := os.WriteFile(active.Path, []byte("replacement"), 0o600); err == nil {
		t.Fatal("the verified image was writable before process creation")
	}
	if err := os.Rename(active.Path, active.Path+".old"); err == nil {
		t.Fatal("the verified image could be renamed before process creation")
	}
	if data, err := os.ReadFile(active.Path); err != nil || string(data) != "verified" {
		t.Fatalf("could not read the original image: %q, %v", data, err)
	}
}
