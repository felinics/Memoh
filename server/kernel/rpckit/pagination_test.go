package rpckit_test

import (
	"testing"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestSortDirectionProtoRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		proto commonv1.SortDirection
		want  pagination.SortDir
	}{
		{proto: commonv1.SortDirection_SORT_DIRECTION_UNSPECIFIED, want: ""},
		{proto: commonv1.SortDirection_SORT_DIRECTION_ASC, want: pagination.SortAsc},
		{proto: commonv1.SortDirection_SORT_DIRECTION_DESC, want: pagination.SortDesc},
	}
	for _, tc := range cases {
		if got := rpckit.SortDirFromProto(tc.proto); got != tc.want {
			t.Fatalf("SortDirFromProto(%v) = %q, want %q", tc.proto, got, tc.want)
		}
		if got := rpckit.SortDirToProto(tc.want); got != tc.proto {
			t.Fatalf("SortDirToProto(%q) = %v, want %v", tc.want, got, tc.proto)
		}
	}

	if got := rpckit.SortDirFromProto(commonv1.SortDirection(99)); got != pagination.SortDir("invalid") {
		t.Fatalf("SortDirFromProto(99) = %q, want %q", got, "invalid")
	}
	if got := rpckit.SortDirToProto(pagination.SortDir("invalid")); got != commonv1.SortDirection_SORT_DIRECTION_UNSPECIFIED {
		t.Fatalf("SortDirToProto(invalid) = %v, want UNSPECIFIED", got)
	}
}
