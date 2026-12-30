//go:build darwin

package service

import (
	"strings"
	"testing"
)

func TestEncodeOneShotPlistOmitsKeepAlive(t *testing.T) {
	text, err := encodeOneShotPlist("ai.memoh.client.update.0123456789abcdef", []string{"/tmp/upd/memoh", "__self-update", "--transaction", "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "<key>RunAtLoad</key><true/>") {
		t.Fatalf("expected RunAtLoad=true in one-shot plist:\n%s", text)
	}
	if strings.Contains(text, "KeepAlive") {
		t.Fatalf("one-shot updater plist must not set KeepAlive:\n%s", text)
	}
}
