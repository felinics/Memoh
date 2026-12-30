package agentcli

import "github.com/felinics/memoh/v2/cli/clikit"

const (
	// SessionArchive hides an owned session from the default listing.
	SessionArchive   = "session archive"
	sessionRename    = "session rename"
	sessionUnarchive = "session unarchive"

	// self selects the session that started the execution.
	self = "self"
)

// Directory commands address a session by position and take effect before the
// reply, so they need no message ID.
func isSessionDirectory(path string) bool {
	return path == sessionRename || path == SessionArchive || path == sessionUnarchive
}

func directoryCatalog(session func(Access) bool) []command {
	return []command{
		{sessionRename, session, []clikit.FlagSpec{{Name: nameFlag, ValueName: nameValue, Required: true}}},
		{SessionArchive, session, nil},
		{sessionUnarchive, session, nil},
	}
}

// Reject an empty ID here: an omitted request target means the current session.
func validateSessionTarget(args []string) error {
	if args[0] != self && !validUUID(args[0]) {
		return errInvalid
	}
	return nil
}

func (r *Request) bindArgs(args []string) {
	switch {
	case !isSessionDirectory(r.Path):
		if len(args) != 0 {
			r.ScheduleID = args[0]
		}
	case args[0] != self:
		r.Target = args[0]
	}
}
