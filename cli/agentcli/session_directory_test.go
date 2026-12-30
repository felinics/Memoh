package agentcli

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func TestSessionDirectoryArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want Request
	}{
		{[]string{"session", "rename", "self", "--name", "  Release notes "}, Request{Path: "session rename", Label: "Release notes", Name: "Release notes"}},
		{[]string{"session", "rename", "--name=--help", target}, Request{Path: "session rename", Target: target, Label: "--help", Name: "--help"}},
		{[]string{"session", "archive", "self"}, Request{Path: SessionArchive}},
		{[]string{"session", "archive", target}, Request{Path: SessionArchive, Target: target}},
		{[]string{"session", "unarchive", "self"}, Request{Path: "session unarchive"}},
		{[]string{"session", "unarchive", target}, Request{Path: "session unarchive", Target: target}},
	} {
		got, err := Parse(t.Context(), tc.args)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%q: got %+v, %v; want %+v", tc.args, got, err, tc.want)
		}
		if !got.HasSideEffects() {
			t.Fatalf("%q: a lost reply would not be reported as unknown", tc.args)
		}
	}
}

func TestSessionDirectoryRejectsUnclearTargetsAndNames(t *testing.T) {
	t.Parallel()
	for _, path := range [][]string{{"session", "rename"}, {"session", "archive"}, {"session", "unarchive"}} {
		var name []string
		if path[1] == "rename" {
			name = []string{"--name", "private"}
		}
		for _, args := range [][]string{
			nil,
			{""},
			{" "},
			{"SELF"},
			{"private"},
			{"asess_01jqq5keq0f00b72qj1z9ar44e"},
			{"00000000-0000-0000-0000-000000000000"},
			{"018F8D35-2E33-72CE-A8E9-1A1A8F217046"},
			{target, target},
			{"self", "--agent", target},
			{"self", "--session", target},
			{"self", "--message-id", message},
			{"self", "--expected-turn-clock=1"},
		} {
			line := slices.Concat(path, args, name)
			got, err := Parse(t.Context(), line)
			if !errors.Is(err, errInvalid) || !reflect.DeepEqual(got, Request{}) {
				t.Fatalf("accepted %q: %+v, %v", line, got, err)
			}
		}
	}
	for _, line := range [][]string{
		{"session", "rename", "self"},
		{"session", "rename", "self", "--name"},
		{"session", "rename", "self", "--name="},
		{"session", "rename", "self", "--name", " \t"},
		{"session", "rename", "self", "private"},
		{"session", "archive", "self", "--name", "private"},
	} {
		if got, err := Parse(t.Context(), line); !errors.Is(err, errInvalid) || !reflect.DeepEqual(got, Request{}) {
			t.Fatalf("accepted %q: %+v, %v", line, got, err)
		}
	}
}

func TestSessionDirectoryHelp(t *testing.T) {
	t.Parallel()
	access := Access{Session: true}
	for path, want := range map[string]string{
		"rename":    "memoh session rename UUID|self --name NAME\n",
		"archive":   "memoh session archive UUID|self\n",
		"unarchive": "memoh session unarchive UUID|self\n",
	} {
		topic := []string{"session", path}
		if got := Help(topic, access); got != want {
			t.Fatalf("%s help: %q", path, got)
		}
		if got := Help(topic, Access{ProvidersRead: true, ProvidersWrite: true}); got != "" {
			t.Fatalf("%s help shown without session access: %q", path, got)
		}
	}
}
