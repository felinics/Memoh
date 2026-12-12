package rpckit

import (
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/timewindow"
)

// TimeWindowFromProto converts a protobuf commonv1.TimeWindow enum into a timewindow.Window value.
// Unspecified values return an empty Window and unknown enum values return an unrecognized marker
// so timewindow.Resolve produces structured FieldViolations.
func TimeWindowFromProto(w commonv1.TimeWindow) timewindow.Window {
	switch w {
	case commonv1.TimeWindow_TIME_WINDOW_UNSPECIFIED:
		return ""
	case commonv1.TimeWindow_TIME_WINDOW_LAST_1H:
		return timewindow.Last1h
	case commonv1.TimeWindow_TIME_WINDOW_LAST_24H:
		return timewindow.Last24h
	case commonv1.TimeWindow_TIME_WINDOW_LAST_7D:
		return timewindow.Last7d
	case commonv1.TimeWindow_TIME_WINDOW_LAST_30D:
		return timewindow.Last30d
	default:
		return timewindow.Window("invalid")
	}
}

// TimeWindowToProto converts a validated timewindow.Window back to its protobuf commonv1.TimeWindow enum.
func TimeWindowToProto(w timewindow.Window) commonv1.TimeWindow {
	switch w {
	case timewindow.Last1h:
		return commonv1.TimeWindow_TIME_WINDOW_LAST_1H
	case timewindow.Last24h:
		return commonv1.TimeWindow_TIME_WINDOW_LAST_24H
	case timewindow.Last7d:
		return commonv1.TimeWindow_TIME_WINDOW_LAST_7D
	case timewindow.Last30d:
		return commonv1.TimeWindow_TIME_WINDOW_LAST_30D
	default:
		return commonv1.TimeWindow_TIME_WINDOW_UNSPECIFIED
	}
}
