package patch

import (
	"errors"
	"io/fs"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	maxBytes = 1 << 20
	maxFiles = 64
	maxHunks = 256
	maxLines = 64 << 10
	maxTotal = 8 << 20

	opAdd    = "add"
	opUpdate = "update"
	opMove   = "move"
	opDelete = "delete"
)

// ErrInvalid indicates malformed patch text or an unsafe project path.
var ErrInvalid = errors.New("patch: invalid patch or project path")

// ErrConflict means the requested edit did not have a unique target.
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
	data           []byte
	before         string
	mode           fs.FileMode
	added, removed int
}

type hunk struct {
	anchor    string
	old, next []string
	atEnd     bool
}

func text(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// Reserve both sides of a move. A patch cannot also replace a parent of a
// selected file. Compare canonical spellings without changing the target path.
func (p *parser) reserve(name string) error {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\r\n") || strings.TrimSpace(name) != name {
		return ErrInvalid
	}
	if len(name) > 4096 || strings.Count(name, "/") > 32 {
		return public.ErrFileLimit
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

func parse(input string) ([]edit, error) {
	if len(input) > maxBytes || strings.Count(input, "\n") > maxLines {
		return nil, public.ErrFileLimit
	}
	if !text(input) {
		return nil, ErrInvalid
	}
	input = strings.ReplaceAll(input, "\r\n", "\n")
	if strings.ContainsRune(input, '\r') {
		return nil, ErrInvalid
	}
	lines := strings.Split(strings.TrimSuffix(input, "\n"), "\n")
	if len(lines) < 3 || lines[0] != "*** Begin Patch" || lines[len(lines)-1] != "*** End Patch" {
		return nil, ErrInvalid
	}
	p := parser{lines: lines[1 : len(lines)-1], paths: make(map[string]bool)}
	var edits []edit
	for len(p.lines) > 0 {
		if len(edits) >= maxFiles {
			return nil, public.ErrFileLimit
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
	header, name, ok := strings.Cut(p.lines[0], ": ")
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

func (p *parser) update(e *edit) error {
	e.op = opUpdate
	if len(p.lines) > 0 && strings.HasPrefix(p.lines[0], "*** Move to: ") {
		e.op = opMove
		e.to = strings.TrimPrefix(p.lines[0], "*** Move to: ")
		if err := p.reserve(e.to); err != nil {
			return err
		}
		p.lines = p.lines[1:]
	}
	for len(p.lines) > 0 && (p.lines[0] == "@@" || strings.HasPrefix(p.lines[0], "@@ ")) {
		p.hunks++
		if p.hunks > maxHunks {
			return public.ErrFileLimit
		}
		h, err := p.hunk(e)
		if err != nil {
			return err
		}
		e.hunks = append(e.hunks, h)
		if h.atEnd {
			// The next line must be a file header or the end of the patch.
			break
		}
	}
	if e.to == "" && len(e.hunks) == 0 {
		return ErrInvalid
	}
	return nil
}

func (p *parser) hunk(e *edit) (hunk, error) {
	h := hunk{anchor: strings.TrimPrefix(p.lines[0][2:], " ")}
	p.lines = p.lines[1:]
	changes := e.added + e.removed
body:
	for len(p.lines) > 0 && p.lines[0] != "" {
		line := p.lines[0]
		switch line[0] {
		case ' ':
			h.old = append(h.old, line[1:])
			h.next = append(h.next, line[1:])
		case '+':
			h.next = append(h.next, line[1:])
			e.added++
		case '-':
			h.old = append(h.old, line[1:])
			e.removed++
		default:
			break body
		}
		p.lines = p.lines[1:]
	}
	if changes == e.added+e.removed {
		return hunk{}, ErrInvalid
	}
	if len(p.lines) > 0 && p.lines[0] == "*** End of File" {
		h.atEnd = true
		p.lines = p.lines[1:]
	}
	return h, nil
}
