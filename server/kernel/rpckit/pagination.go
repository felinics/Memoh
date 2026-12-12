package rpckit

import (
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// SortDirFromProto converts a protobuf commonv1.SortDirection enum into a pagination.SortDir value.
// Unspecified values return an empty SortDir and unknown enum values return an unrecognized marker
// so pagination.ResolveSortDirection produces structured FieldViolations.
func SortDirFromProto(dir commonv1.SortDirection) pagination.SortDir {
	switch dir {
	case commonv1.SortDirection_SORT_DIRECTION_UNSPECIFIED:
		return ""
	case commonv1.SortDirection_SORT_DIRECTION_ASC:
		return pagination.SortAsc
	case commonv1.SortDirection_SORT_DIRECTION_DESC:
		return pagination.SortDesc
	default:
		return pagination.SortDir("invalid")
	}
}

// SortDirToProto converts a validated pagination.SortDir back to its protobuf commonv1.SortDirection enum.
func SortDirToProto(dir pagination.SortDir) commonv1.SortDirection {
	switch dir {
	case pagination.SortAsc:
		return commonv1.SortDirection_SORT_DIRECTION_ASC
	case pagination.SortDesc:
		return commonv1.SortDirection_SORT_DIRECTION_DESC
	default:
		return commonv1.SortDirection_SORT_DIRECTION_UNSPECIFIED
	}
}
