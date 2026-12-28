package patch

import (
	"errors"
	"io/fs"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
)

const (
	// MaxInputBytes limits the UTF-8 patch before newline normalization.
	MaxInputBytes = 1 << 20

	// Source and resulting files have a separate per-file limit.
	maxBytes = 1 << 20
	maxFiles = 64
	maxHunks = 256
	maxLines = 64 << 10
	maxTotal = 8 << 20

	opAdd          = "add"
	opUpdate       = "update"
	opMove         = "move"
	opDelete       = "delete"
	endPatchMarker = "*** End Patch"
)

// ErrInvalid indicates malformed patch text or an unsafe project path.
var ErrInvalid = errors.New("patch: invalid patch or project path")

// ErrConflict means the requested edit could not be matched or collided with another change.
var ErrConflict = errors.New("patch: missing, ambiguous or changed target")

type parser struct {
	lines []string
	paths map[string]bool
	hunks int
}

type edit struct {
	path, to       string
	op             string
	hunks          []hunk
	data, before   []byte
	mode           fs.FileMode
	added, removed int
}

type contextPair struct {
	oldIdx, newIdx int
}

type hunk struct {
	anchor    string
	old, next []string
	context   []contextPair
	atEnd     bool
}

func isFileHeader(line string) bool {
	return strings.HasPrefix(line, "*** Add File: ") ||
		strings.HasPrefix(line, "*** Delete File: ") ||
		strings.HasPrefix(line, "*** Update File: ")
}

func trimRightSpace(line string) string {
	return strings.TrimRightFunc(line, unicode.IsSpace)
}

func text(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// Reserve both sides of a move. A patch cannot also replace a parent of a
// selected file. Compare canonical spellings without changing the target path.
func (p *parser) reserve(name string) error {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\r\n") || strings.TrimSpace(name) != name {
		return ErrInvalid
	}
	if len(name) > 4096 || strings.Count(name, "/") > 32 {
		return fileops.ErrFileLimit
	}
	key := strings.ToLower(norm.NFC.String(name))
	for existing := range p.paths {
		if existing == key || strings.HasPrefix(key, existing+"/") || strings.HasPrefix(existing, key+"/") {
			return ErrConflict
		}
	}
	p.paths[key] = true
	return nil
}

// Validate checks patch syntax, paths and static limits without accessing files.
func Validate(input string) error {
	_, err := parse(input)
	return err
}

func parse(input string) ([]edit, error) {
	if len(input) > MaxInputBytes || strings.Count(input, "\n") > maxLines {
		return nil, fileops.ErrFileLimit
	}
	if !text(input) {
		return nil, ErrInvalid
	}
	input = strings.ReplaceAll(input, "\r\n", "\n")
	if strings.ContainsRune(input, '\r') {
		return nil, ErrInvalid
	}
	lines := strings.Split(input, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "*** Begin Patch" || strings.TrimSpace(lines[len(lines)-1]) != endPatchMarker {
		return nil, ErrInvalid
	}
	p := parser{lines: lines[1 : len(lines)-1], paths: make(map[string]bool)}
	var edits []edit
	for len(p.lines) > 0 {
		if len(edits) >= maxFiles {
			return nil, fileops.ErrFileLimit
		}
		e, err := p.file()
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
	}
	return edits, nil
}

func (p *parser) file() (edit, error) {
	header, name, ok := strings.Cut(strings.TrimSpace(p.lines[0]), ": ")
	if !ok {
		return edit{}, ErrInvalid
	}
	if err := p.reserve(name); err != nil {
		return edit{}, err
	}
	p.lines = p.lines[1:]
	e := edit{path: name, mode: 0o644}
	switch header {
	case "*** Add File":
		e.op = opAdd
		for len(p.lines) > 0 && strings.HasPrefix(p.lines[0], "+") {
			e.data = append(e.data, p.lines[0][1:]...)
			e.data = append(e.data, '\n')
			p.lines = p.lines[1:]
			e.added++
		}
	case "*** Delete File":
		e.op = opDelete
	case "*** Update File":
		if err := p.update(&e); err != nil {
			return edit{}, err
		}
	default:
		return edit{}, ErrInvalid
	}
	return e, nil
}

func (p *parser) updateHeader(e *edit) error {
	if len(p.lines) == 0 {
		return nil
	}
	if line := trimRightSpace(p.lines[0]); strings.HasPrefix(line, "*** Move to: ") {
		e.op = opMove
		e.to = strings.TrimPrefix(line, "*** Move to: ")
		if err := p.reserve(e.to); err != nil {
			return err
		}
		p.lines = p.lines[1:]
	}
	return nil
}

func (p *parser) nextChunkAnchor(e *edit, afterEOF bool) (string, bool, error) {
	for len(p.lines) > 0 {
		raw := p.lines[0]
		line := trimRightSpace(raw)
		if isFileHeader(line) || line == endPatchMarker {
			return "", false, nil
		}
		if afterEOF {
			if line == "" {
				p.lines = p.lines[1:]
				continue
			}
			if line != "@@" && !strings.HasPrefix(line, "@@ ") {
				return "", false, ErrInvalid
			}
		}
		if line == "@@" || strings.HasPrefix(line, "@@ ") {
			p.lines = p.lines[1:]
			return strings.TrimPrefix(line[2:], " "), true, nil
		}
		if len(e.hunks) == 0 && (raw == "" || raw[0] == ' ' || raw[0] == '+' || raw[0] == '-') {
			// The first chunk in an update directive may omit the @@ marker.
			return "", true, nil
		}
		return "", false, ErrInvalid
	}
	return "", false, nil
}

func (p *parser) update(e *edit) error {
	e.op = opUpdate
	if err := p.updateHeader(e); err != nil {
		return err
	}
	afterEOF := false
	for len(p.lines) > 0 {
		anchor, ok, err := p.nextChunkAnchor(e, afterEOF)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		p.hunks++
		if p.hunks > maxHunks {
			return fileops.ErrFileLimit
		}
		h, err := p.hunk(e, anchor)
		if err != nil {
			return err
		}
		e.hunks = append(e.hunks, h)
		afterEOF = h.atEnd
	}
	if e.to == "" && (len(e.hunks) == 0 || e.added+e.removed == 0) {
		return ErrInvalid
	}
	return nil
}

func (p *parser) addChunkLine(e *edit, h *hunk, raw string) error {
	switch {
	case raw == "":
		h.context = append(h.context, contextPair{len(h.old), len(h.next)})
		h.old = append(h.old, "")
		h.next = append(h.next, "")
	case raw[0] == ' ':
		h.context = append(h.context, contextPair{len(h.old), len(h.next)})
		h.old = append(h.old, raw[1:])
		h.next = append(h.next, raw[1:])
	case raw[0] == '+':
		h.next = append(h.next, raw[1:])
		e.added++
	case raw[0] == '-':
		h.old = append(h.old, raw[1:])
		e.removed++
	default:
		return ErrInvalid
	}
	return nil
}

func (p *parser) hunk(e *edit, anchor string) (hunk, error) {
	h := hunk{anchor: anchor}
	for len(p.lines) > 0 {
		raw := p.lines[0]
		line := trimRightSpace(raw)
		if isFileHeader(line) || line == endPatchMarker || line == "@@" || strings.HasPrefix(line, "@@ ") {
			break
		}
		if line == "*** End of File" {
			if len(h.old) == 0 && len(h.next) == 0 {
				return hunk{}, ErrInvalid
			}
			h.atEnd = true
			p.lines = p.lines[1:]
			break
		}
		if err := p.addChunkLine(e, &h, raw); err != nil {
			return hunk{}, err
		}
		p.lines = p.lines[1:]
	}
	if len(h.old) == 0 && len(h.next) == 0 {
		return hunk{}, ErrInvalid
	}
	return h, nil
}
