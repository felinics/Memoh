package clientdist

import "testing"

func TestSupportsPortalEnrollmentApproval(t *testing.T) {
	const minimum = "0.0.2-SNAPSHOT.24"
	for _, tc := range []struct {
		version, minimum string
		want             bool
	}{
		{minimum, "", false},
		{"0.0.2-SNAPSHOT.21", minimum, false},
		{"0.0.2-SNAPSHOT.22", minimum, false},
		{"0.0.2-SNAPSHOT.23", minimum, false},
		{minimum, minimum, true},
		{"0.0.2-SNAPSHOT.100", minimum, true},
		{"0.0.2", minimum, true},
		{minimum, "0.0.2", false},
		{"0.0.3-SNAPSHOT.1", minimum, true},
		{"0.0.2-SNAPSHOT.025", minimum, false},
		{"v0.0.3", minimum, false},
		{"0.0.3", "0.0.02", false},
		{"0.0.3 ", minimum, false},
	} {
		if got := SupportsPortalEnrollmentApproval(tc.version, tc.minimum); got != tc.want {
			t.Errorf("SupportsPortalEnrollmentApproval(%q, %q) = %t, want %t", tc.version, tc.minimum, got, tc.want)
		}
	}
}
