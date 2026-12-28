package link

import (
	"errors"
	"math"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

// A file failure qualifies the failing step, not the transport. A context
// mismatch alone is a patch conflict, not evidence of a stale file revision.
func validPatchFailure(result *patch.Result, failure linkv1.FileStatus) bool {
	for _, change := range result.Changes {
		switch change.Status {
		case patch.Applied, patch.Unattempted:
			continue
		case patch.Conflict:
			return failure == linkv1.FileStatus_FILE_STATUS_UNSPECIFIED || failure == linkv1.FileStatus_FILE_STATUS_CONFLICT ||
				failure == linkv1.FileStatus_FILE_STATUS_EXISTS || failure == linkv1.FileStatus_FILE_STATUS_NOT_FOUND
		case patch.Unknown:
			return failure == linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME
		case patch.Rejected:
			return failure == linkv1.FileStatus_FILE_STATUS_INVALID || failure == linkv1.FileStatus_FILE_STATUS_DENIED ||
				failure == linkv1.FileStatus_FILE_STATUS_LIMIT || failure == linkv1.FileStatus_FILE_STATUS_UNSUPPORTED ||
				failure == linkv1.FileStatus_FILE_STATUS_IO_ERROR
		}
	}
	return failure == linkv1.FileStatus_FILE_STATUS_UNSPECIFIED
}

func decodePatchResult(req files.Request, wire *linkv1.FilePatchResult) (files.Result, error) {
	if len(wire.GetChanges()) > files.MaxEntries {
		return files.Result{}, public.ErrOutcomeUnknown
	}
	result := &patch.Result{Changes: make([]patch.Change, len(wire.GetChanges()))}
	for i, change := range wire.GetChanges() {
		result.Changes[i] = patch.Change{
			Operation: change.GetOperation(), Status: patch.Status(change.GetStatus()), Moved: change.GetMoved(),
			Added: int(change.GetAdded()), Removed: int(change.GetRemoved()),
		}
	}
	if !result.Matches(string(req.Data)) || !validPatchFailure(result, wire.GetFailure()) {
		return files.Result{}, public.ErrOutcomeUnknown
	}
	return files.Result{Patch: result, PatchError: fileFailures[wire.GetFailure()]}, nil
}

func patchFailure(cause error) (linkv1.FileStatus, bool) {
	if cause == nil {
		return linkv1.FileStatus_FILE_STATUS_UNSPECIFIED, true
	}
	var failure linkv1.FileStatus
	for code, err := range fileFailures {
		if errors.Is(cause, err) {
			if failure != linkv1.FileStatus_FILE_STATUS_UNSPECIFIED {
				return 0, false
			}
			failure = code
		}
	}
	return failure, failure != linkv1.FileStatus_FILE_STATUS_UNSPECIFIED
}

func encodePatchResult(req files.Request, result files.Result) *linkv1.FilePatchResult {
	if result.Patch == nil || result.Data != nil || result.Info != (public.FileInfo{}) || result.Revision != "" ||
		result.Entries != nil || result.NextCursor != "" || result.Path != "" || !result.Patch.Matches(string(req.Data)) {
		return nil
	}
	failure, ok := patchFailure(result.PatchError)
	if !ok || !validPatchFailure(result.Patch, failure) {
		return nil
	}
	return encodePatchChanges(result.Patch.Changes, failure)
}

func encodePatchChanges(changes []patch.Change, failure linkv1.FileStatus) *linkv1.FilePatchResult {
	wire := &linkv1.FilePatchResult{Failure: failure, Changes: make([]*linkv1.FilePatchChange, len(changes))}
	for i, change := range changes {
		if change.Added < 0 || change.Added > math.MaxInt32 || change.Removed < 0 || change.Removed > math.MaxInt32 {
			return nil
		}
		wire.Changes[i] = &linkv1.FilePatchChange{
			Operation: change.Operation, Status: string(change.Status), Moved: change.Moved,
			Added: int32(change.Added), Removed: int32(change.Removed),
		}
	}
	return wire
}
