package toolclient

import (
	"bytes"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

func TestRunRootRequiresSocketEvenForAskHelp(t *testing.T) {
	t.Setenv(toolipc.SocketEnv, "")
	t.Setenv("MEMOH_TOKEN", "private")
	for _, args := range [][]string{
		{"ask", "create", "--message-id", "private", "--json", "private"},
		{"ask", "list"},
		{"ask", "--help"},
		{"ask", "create", "--help"},
		{"agent", "sql", "--help"},
		{"--help"},
		{"tool", "list"},
	} {
		var stdout, stderr bytes.Buffer
		if code := RunRoot(t.Context(), args, nil, &stdout, &stderr); code != 69 || stdout.Len() != 0 || stderr.String() != "memoh tool is unavailable\n" {
			t.Fatal("missing socket must not expose user help or consult a login")
		}
	}
}

func TestRunRootRejectsOtherCommandsBeforeIPC(t *testing.T) {
	t.Setenv(toolipc.SocketEnv, "")
	for _, args := range [][]string{
		{},
		{"tool"},
		{"tool", "ask", "create", "--json", "private"},
		{"tool", "ask", "get", "1"},
		{"tool", "ask", "list"},
		{"tool", "unknown"},
		{"tool", "list", "--token=private"},
		{"tool", "help", "--stdin", "private"},
		{"tool", "list", "--stdin"},
		{"ask", "create", "--stdin"},
		{"ask", "get", "--stdin"},
		{"ask", "list", "--stdin"},
		{"ask", "--help", "private"},
		{"ask", "answer"},
		{"ask", "wait"},
		{"agent", "tool", "list"},
		{"agent", "session", "list"},
		{"agent", "provider", "list"},
		{"session", "submit"},
		{"auth", "login"},
		{"--server", "private", "ask", "list"},
	} {
		var stdout, stderr bytes.Buffer
		input := strings.NewReader("private input")
		code := RunRoot(t.Context(), args, input, &stdout, &stderr)
		if code != 64 || stdout.Len() != 0 || stderr.String() != "Usage: memoh tool <command>\n" || input.Len() != len("private input") {
			t.Fatal("unexpected command reached IPC, read input or changed the fixed usage error")
		}
	}
}
