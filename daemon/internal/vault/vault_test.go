package vault

import (
	"testing"
)

func TestPairingBindsWorkspaceAndConnector(t *testing.T) {
	t.Parallel()
	const origin = "https://connector.example"
	const id = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	first, err := NewTarget(origin, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		server, workspace string
		valid             bool
	}{
		{"https://other.example", id, true},
		{origin, "wks_01j9bjq7rkf0tbgt3a5c7w2nce", true},
		{origin, "usr_01j9bjq7rkf0tbgt3a5c7w2ncd", false},
		{origin, "wks_00000000000000000000000000", false},
		{"", id, false},
	} {
		other, e := NewTarget(tc.server, tc.workspace)
		if (e == nil) != tc.valid || other == first {
			t.Error("invalid pairing scope")
		}
	}
}
