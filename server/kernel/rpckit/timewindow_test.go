package rpckit_test

import (
	"testing"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/timewindow"
)

func TestTimeWindowProtoRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		proto commonv1.TimeWindow
		want  timewindow.Window
	}{
		{proto: commonv1.TimeWindow_TIME_WINDOW_UNSPECIFIED, want: ""},
		{proto: commonv1.TimeWindow_TIME_WINDOW_LAST_1H, want: timewindow.Last1h},
		{proto: commonv1.TimeWindow_TIME_WINDOW_LAST_24H, want: timewindow.Last24h},
		{proto: commonv1.TimeWindow_TIME_WINDOW_LAST_7D, want: timewindow.Last7d},
		{proto: commonv1.TimeWindow_TIME_WINDOW_LAST_30D, want: timewindow.Last30d},
	}
	for _, tc := range cases {
		if got := rpckit.TimeWindowFromProto(tc.proto); got != tc.want {
			t.Fatalf("TimeWindowFromProto(%v) = %q, want %q", tc.proto, got, tc.want)
		}
		if got := rpckit.TimeWindowToProto(tc.want); got != tc.proto {
			t.Fatalf("TimeWindowToProto(%q) = %v, want %v", tc.want, got, tc.proto)
		}
	}

	if got := rpckit.TimeWindowFromProto(commonv1.TimeWindow(99)); got != timewindow.Window("invalid") {
		t.Fatalf("TimeWindowFromProto(99) = %q, want %q", got, "invalid")
	}
	if got := rpckit.TimeWindowToProto(timewindow.Window("invalid")); got != commonv1.TimeWindow_TIME_WINDOW_UNSPECIFIED {
		t.Fatalf("TimeWindowToProto(invalid) = %v, want UNSPECIFIED", got)
	}
}
