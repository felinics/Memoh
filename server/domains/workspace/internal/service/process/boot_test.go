package process

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestStartRequiresTheRequestedModeFromTheDaemon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		exec, pty bool
		tty, ok   bool
	}{
		{"pipes", true, false, false, true},
		{"PTY", true, true, true, true},
		{"PTY without support", true, false, true, false},
		{"pipes without execution", false, true, false, false},
		{"PTY without execution", false, true, true, false},
	} {
		err := checkBoot(Boot{SupportsExec: tc.exec, SupportsPTY: tc.pty, CredentialID: domain.NewCredentialID(), Sequence: 1, Epoch: 1}, tc.tty)
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		_ = apperrtest.RequireCode(t, err, public.CodeProtocolUnsupported)
	}
}

func TestWriteBindingCoversEndOfInput(t *testing.T) {
	t.Parallel()
	open := WriteRequest{Data: []byte("x")}
	closing := open
	closing.CloseStdin = true
	if open.binding() == closing.binding() {
		t.Fatal("a write grant also covered closing the input")
	}
}
