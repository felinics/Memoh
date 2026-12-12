package projects

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"unicode/utf8"
)

// Output is a snapshot taken on request. The browser packages precisely these
// reviewed bytes, never a second read of a potentially different file.
type Output struct {
	Reply     *ReplyCandidate `json:"reply,omitempty"`
	Filename  string          `json:"filename" validate:"required"`
	RunID     string          `json:"run_id" validate:"required"`
	Content   string          `json:"content,omitempty"`
	Size      int             `json:"size" validate:"required"`
	SHA256    string          `json:"sha256,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
}

func (o *Output) Read(r io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return err
	}
	if len(data) > MaxFileBytes || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || len(bytes.TrimSpace(data)) == 0 {
		return ErrFileInvalid
	}
	o.Content = string(data)
	o.Size = len(data)
	o.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	return nil
}
