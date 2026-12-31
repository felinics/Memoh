package sessionoperator_test

import (
	"testing"
	"uuid"

	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestOpeningConversationID(t *testing.T) {
	t.Parallel()
	// Keep recovery stable across CLI and service upgrades, including wraparound.
	for msg, want := range map[string]string{
		"0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c05": "0197a3a0-7c1e-7a53-9dd0-ae8ecea5f236",
		"0197a3a0-7c1e-4a53-9d5e-3f1f5a6b7cff": "0197a3a0-7c1e-4a53-9dd0-ae8ecea5f230",
		"00000000-0000-0000-0000-0000000000ff": "00000000-0000-0000-0072-6f6f743a7630",
		"00000000-0000-0000-008e-91918cc68acf": "00000000-0000-0000-0072-6f6f743a7631",
	} {
		if got := op.OpeningConversationID(msg).String(); got != want {
			t.Fatalf("opening %s mapped to %s, want %s", msg, got, want)
		}
	}
	for _, invalid := range []string{"", "invalid", uuid.Nil().String(), "0197A3A0-7C1E-7A53-9D5E-3F1F5A6B7C05"} {
		if op.OpeningConversationID(invalid) != uuid.Nil() {
			t.Fatalf("accepted invalid opening ID %q", invalid)
		}
	}
}
