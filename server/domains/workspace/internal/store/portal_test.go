package store

import (
	"testing"
	"time"
)

func TestEnrollmentCapacityAfterReplacement(t *testing.T) {
	t.Parallel()
	if enrollmentTTL != 15*time.Minute {
		t.Fatal("legacy exchange window changed")
	}
	for _, tc := range []struct{ limit, lastAllowed int64 }{
		{maxIssuedPortalPerUser, 4}, {maxActiveEnrollments, 99},
	} {
		if checkEnrollmentCapacity(tc.lastAllowed, tc.limit) != nil ||
			checkEnrollmentCapacity(tc.lastAllowed+1, tc.limit) == nil ||
			checkEnrollmentCapacity(tc.lastAllowed+2, tc.limit) == nil {
			t.Fatalf("incorrect capacity boundary after replacement: %d", tc.limit)
		}
	}
}
