package patch

// Valid checks the evidence available without the input. Preflight can fail
// anywhere with no writes. Once writes start, only a contiguous prefix can
// succeed, followed by at most one failure and no further attempts.
func (r *Result) Valid() bool {
	if r == nil || len(r.Changes) == 0 || len(r.Changes) > maxFiles {
		return false
	}
	lines, deleted := 0, 0
	for _, c := range r.Changes {
		if c.Added < 0 || c.Added > maxLines || c.Removed < 0 || c.Removed > maxBytes || !c.validOperation() {
			return false
		}
		if c.Operation == opDelete {
			// Deleted lines come from the source, not the patch text.
			deleted += c.Removed
		} else {
			lines += c.Added + c.Removed
		}
	}
	return lines <= maxLines && deleted <= maxTotal && r.validOrder()
}

func (r *Result) validOrder() bool {
	applied, failed := 0, false
	for i, c := range r.Changes {
		if c.Status == Unattempted {
			continue
		}
		if failed {
			return false
		}
		// A skipped prefix is possible only during read-only preflight.
		if i != applied && (applied != 0 || c.Moved || (c.Status != Rejected && c.Status != Conflict)) {
			return false
		}
		switch c.Status {
		case Applied:
			applied++
		case Rejected, Conflict, Unknown:
			failed = true
		default:
			return false
		}
	}
	return failed || applied == len(r.Changes)
}

func (c *Change) validOperation() bool {
	if c.Status != Applied && (c.Added != 0 || c.Removed != 0) {
		return false
	}
	if c.Moved && (c.Operation != opMove || c.Status == Unattempted) {
		return false
	}
	switch c.Operation {
	case opAdd:
		return c.Removed == 0
	case opDelete:
		return c.Added == 0
	case opUpdate:
		return c.Status != Applied || c.Added+c.Removed > 0
	case opMove:
		return c.Status != Applied || c.Moved
	default:
		return false
	}
}

// Matches also checks each operation against the same parser used by Apply.
// A delete's source line count cannot be inferred from the input.
func (r *Result) Matches(input string) bool {
	edits, err := parse(input)
	return err == nil && r.matches(edits)
}

func (r *Result) matches(edits []edit) bool {
	if !r.Valid() || len(edits) != len(r.Changes) {
		return false
	}
	for i, c := range r.Changes {
		e := &edits[i]
		if c.Operation != e.op {
			return false
		}
		if c.Status == Applied {
			if c.Added != e.added || (e.op != opDelete && c.Removed != e.removed) {
				return false
			}
		} else if c.Moved && len(e.hunks) == 0 {
			// A confirmed rename without a subsequent edit already completed the move.
			return false
		}
	}
	return true
}
