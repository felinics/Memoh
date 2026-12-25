package patch

import (
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Match whole lines against the original file, never against earlier edits.
// The leading separator at each cursor is shared with the preceding line.
func unique(src, pattern string, atEnd bool) (int, error) {
	if atEnd {
		if !strings.HasSuffix(src, pattern) {
			return 0, ErrConflict
		}
		return len(src) - len(pattern), nil
	}
	i := strings.Index(src, pattern)
	if i < 0 || strings.Contains(src[i+1:], pattern) {
		return 0, ErrConflict
	}
	return i, nil
}

func (h hunk) locate(src string) (int, int, error) {
	start := 0
	if h.anchor != "" {
		marker := "\n" + h.anchor + "\n"
		index, err := unique(src, marker, false)
		if err != nil {
			return 0, 0, err
		}
		start = index + len(marker) - 1
	}
	if len(h.old) == 0 {
		switch {
		case h.atEnd:
			start = len(src) - 1
		case h.anchor == "" && len(src) > 1:
			return 0, 0, ErrConflict
		}
		return start, start, nil
	}
	pattern := "\n" + strings.Join(h.old, "\n") + "\n"
	index, err := unique(src[start:], pattern, h.atEnd)
	if err != nil {
		return 0, 0, err
	}
	return start + index, start + index + len(pattern) - 1, nil
}

// Keep a file's line ending convention. A mixed file cannot be rewritten
// without changing unrelated lines.
func normalizeLines(src string) (string, bool, error) {
	if !strings.ContainsRune(src, '\r') {
		return src, false, nil
	}
	if strings.Count(src, "\n") != strings.Count(src, "\r\n") {
		return "", false, ErrInvalid
	}
	src = strings.ReplaceAll(src, "\r\n", "\n")
	if strings.ContainsRune(src, '\r') {
		return "", false, ErrInvalid
	}
	return src, true, nil
}

func rewrite(data []byte, hunks []hunk) ([]byte, error) {
	src, crlf, err := normalizeLines(string(data))
	if err != nil {
		return nil, err
	}
	final := src == "" || strings.HasSuffix(src, "\n")
	if !final {
		src += "\n"
	}
	src = "\n" + src
	var out strings.Builder
	for _, h := range hunks {
		start, end, err := h.locate(src)
		if err != nil {
			return nil, err
		}
		out.WriteString(src[1 : start+1])
		for _, line := range h.next {
			out.WriteString(line)
			out.WriteByte('\n')
		}
		src = src[end:]
	}
	out.WriteString(src[1:])
	next := out.String()
	if !final {
		next = strings.TrimSuffix(next, "\n")
	}
	if crlf {
		next = strings.ReplaceAll(next, "\n", "\r\n")
	}
	if len(next) > maxBytes {
		return nil, public.ErrFileLimit
	}
	return []byte(next), nil
}
