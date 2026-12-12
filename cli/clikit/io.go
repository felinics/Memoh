package clikit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const defaultMaxSecretBytes int64 = 4096

const (
	idempotencyKeyBytes = 16
	defaultDirMode      = 0o750
)

// ReadSecretInput reads a secret value from stdin (when fromStdin is true), from inv.Args[argIdx]
// (when argIdx >= 0 and present), or from an interactive hidden prompt (respecting inv.NoInput).
func ReadSecretInput(
	ctx context.Context,
	inv *Invocation,
	fromStdin bool,
	argIdx int,
	promptLabel string,
	maxBytes int64,
) (string, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxSecretBytes
	}
	hasArg := argIdx >= 0 && argIdx < len(inv.Args)
	if fromStdin {
		if hasArg {
			return "", UsageWithHint(
				"cannot combine --stdin with a positional argument",
				"provide the secret either via --stdin or as a positional argument, not both",
			)
		}
		return readSecretFromReader(inv.Stdin, maxBytes)
	}
	if hasArg {
		val := strings.TrimSpace(inv.Args[argIdx])
		if val == "" {
			return "", Usagef("secret argument must not be empty")
		}
		return val, nil
	}
	if promptLabel == "" {
		promptLabel = "Secret: "
	}
	val, err := inv.PromptSecret(ctx, promptLabel)
	if err != nil {
		return "", err
	}
	if val == "" {
		return "", Usagef("secret input must not be empty")
	}
	return val, nil
}

func readSecretFromReader(r io.Reader, maxBytes int64) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(raw)) > maxBytes {
		return "", Usagef("secret input exceeds maximum length of %d bytes", maxBytes)
	}
	if bytes.ContainsRune(raw, 0) {
		return "", Usagef("secret input must not contain NUL bytes")
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", UsageWithHint(
			"secret input read from stdin must not be empty",
			"pipe a non-empty value into stdin",
		)
	}
	return val, nil
}

// NewIdempotencyKey generates a cryptographically random idempotency key prefixed by prefix
// when non-empty.
func NewIdempotencyKey(prefix string) string {
	buf := make([]byte, idempotencyKeyBytes)
	_, _ = rand.Read(buf)
	token := hex.EncodeToString(buf)
	p := strings.TrimSpace(prefix)
	if p == "" {
		return token
	}
	return p + "_" + token
}

// SplitCSV splits a comma-separated string into trimmed, non-empty elements.
func SplitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// WriteFileAtomic writes data to path atomically via a temporary file in the same directory,
// syncing to disk before renaming and setting perm.
func WriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, defaultDirMode); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := writeSyncClose(tmp, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func writeSyncClose(f *os.File, data []byte, perm fs.FileMode) error {
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
