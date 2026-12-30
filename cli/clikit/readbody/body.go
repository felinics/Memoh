// Package readbody slices visible conversation text without paging history.
package readbody

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
	"uuid"
)

// MaxBytes bounds unescaped UTF-8 bytes, including for the first preview.
const MaxBytes = 8 << 10

var errPosition = errors.New("invalid or stale body position")

// Cursor selects a commit or the next byte of a body in a pinned revision.
type Cursor struct {
	// Commit is the only commit group to fetch.
	Commit int64
	// Revision pins the history query after the first read.
	Revision     *int64
	conversation string
	part         int32
	offset       int
	single       bool
}

// Part holds the single visible message body at a stored part position.
type Part struct {
	// Index is the original part position, not a filtered array index.
	Index int32
	// Field identifies the visible text or reasoning projection.
	Field string
	// Text is the full value before display truncation.
	Text string
}

// Chunk reports the exact raw byte interval and the next --body argument.
type Chunk struct {
	// Revision identifies the conversation history used for this read.
	Revision int64 `json:"revert_clock"`
	// Commit identifies the enclosing commit group.
	Commit int64 `json:"commit_index"`
	// Part identifies the original record within the group.
	Part int32 `json:"part_index"`
	// Field identifies the projected body.
	Field string `json:"field"`
	// Offset counts UTF-8 bytes from the start of this field.
	Offset int `json:"offset"`
	// Data is an exact substring without display markers.
	Data string `json:"data"`
	// NextBody is absent at the end of the requested body.
	NextBody string `json:"next_body,omitzero"`
}

// Parse accepts a positive commit index or a cursor issued by Preview or Read.
func Parse(value string) (Cursor, error) {
	if !strings.Contains(value, ":") {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 {
			return Cursor{}, errPosition
		}
		return Cursor{Commit: n}, nil
	}
	conversation, position, _ := strings.Cut(value, ":")
	id, err := uuid.Parse(conversation)
	if err != nil || id == uuid.Nil() {
		return Cursor{}, errPosition
	}
	c := Cursor{conversation: id.String(), Revision: new(int64)}
	if _, err = fmt.Sscanf(position, "%d:%d:%d:%d:%t", c.Revision, &c.Commit, &c.part, &c.offset, &c.single); err != nil {
		return Cursor{}, errPosition
	}
	if *c.Revision < 0 || c.Commit <= 0 || c.part < 0 || c.offset < 0 || value != c.token() {
		return Cursor{}, errPosition
	}
	return c, nil
}

func prefix(text string) string {
	if len(text) <= MaxBytes {
		return text
	}
	n := MaxBytes
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// Preview returns an appendable prefix. Its cursor stops at this part so
// following it never repeats another item already shown on the history page.
func Preview(conversation string, revision, commit int64, part int32, text string) (string, string) {
	if len(text) <= MaxBytes {
		return text, ""
	}
	data := prefix(text)
	c := Cursor{Commit: commit, Revision: &revision, conversation: conversation, part: part, offset: len(data), single: true}
	return data, c.token()
}

// Read consumes ordered, nonempty bodies from one authorized commit. A
// continuation must match an exact visible position, even across sparse parts.
func (c Cursor) Read(conversation string, revision int64, parts []Part) (Chunk, error) {
	if c.Revision != nil && (*c.Revision != revision || c.conversation != conversation) {
		return Chunk{}, errPosition
	}
	for i, p := range parts {
		if c.Revision != nil && p.Index != c.part {
			continue
		}
		if c.offset >= len(p.Text) || !utf8.RuneStart(p.Text[c.offset]) {
			return Chunk{}, errPosition
		}
		out := Chunk{Revision: revision, Commit: c.Commit, Part: p.Index, Field: p.Field, Offset: c.offset, Data: prefix(p.Text[c.offset:])}
		c.conversation, c.Revision, c.part = conversation, &revision, p.Index
		c.offset += len(out.Data)
		switch {
		case c.offset < len(p.Text):
			out.NextBody = c.token()
		case !c.single && i+1 < len(parts):
			c.part, c.offset = parts[i+1].Index, 0
			out.NextBody = c.token()
		}
		return out, nil
	}
	return Chunk{}, errPosition
}

func (c Cursor) token() string {
	return fmt.Sprintf("%s:%d:%d:%d:%d:%t", c.conversation, *c.Revision, c.Commit, c.part, c.offset, c.single)
}
