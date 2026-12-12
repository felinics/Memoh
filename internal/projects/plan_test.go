package projects

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func examplePlan() Plan {
	return Plan{
		RequestID: uuid.NewString(), Title: " Project ", Goal: " Build a module ",
		Tasks: []Assignment{
			{BotID: uuid.NewString(), Deliverable: Deliverable{Title: "Code", Instruction: "Implement", Filename: "index.mjs"}},
			{BotID: uuid.NewString(), Deliverable: Deliverable{Title: "Tests", Instruction: "Check", Filename: "index.test.mjs"}},
		},
	}
}

func TestPlanBoundary(t *testing.T) {
	plan := examplePlan()
	if field := plan.Normalize(); field != nil || plan.Title != "Project" || plan.Goal != "Build a module" {
		t.Fatalf("normalization: %q, %#v", field, plan)
	}
	for _, name := range []string{"../file.txt", "foo/bar", "..", ".env", "index.mjs", "INDEX.MJS", "CON.txt", "lpt1", "a.", "x\\test", "bad\u0000file", "/abs", strings.Repeat("a", 81)} {
		bad := examplePlan()
		bad.Tasks[1].Filename = name
		if field := bad.Normalize(); field == nil || field.Field != "tasks.filename" {
			t.Errorf("accepted filename %q (%s)", name, field)
		}
	}
	for field, change := range map[string]func(*Plan){
		"request_id":         func(p *Plan) { p.RequestID = " " },
		"title":              func(p *Plan) { p.Title = strings.Repeat("作", 101) },
		"goal":               func(p *Plan) { p.Goal = "\n\t" },
		"tasks":              func(p *Plan) { p.Tasks = p.Tasks[:1] },
		"tasks.bot_id":       func(p *Plan) { p.Tasks[1].BotID = strings.ToUpper(p.Tasks[0].BotID) },
		"tasks.bot_agent_id": func(p *Plan) { p.Tasks[0].BotAgentID = uuid.Nil.String() },
		"tasks.title":        func(p *Plan) { p.Tasks[0].Title = " " },
		"tasks.instruction":  func(p *Plan) { p.Tasks[0].Instruction = "a\x00b" },
	} {
		bad := examplePlan()
		change(&bad)
		if got := bad.Normalize(); got == nil || got.Field != field {
			t.Errorf("invalid %s returned %q", field, got)
		}
	}
}

func TestProposalRequiresCompleteDistinctOutputs(t *testing.T) {
	ok := `{"title":" Demo ","tasks":[{"title":"A","instruction":"Write code","filename":"index.mjs","bot_id":"ignore"},{"title":"B","instruction":"Check it","filename":"test.mjs"}]}`
	p, err := parseProposal("```json\n"+ok+"\n```", 2)
	if err != nil || p.Title != "Demo" || p.Tasks[1].Filename != "test.mjs" {
		t.Fatalf("valid proposal: %#v, %v", p, err)
	}
	for _, raw := range []string{"null", "invalid", ok + "{}", strings.Replace(ok, "test.mjs", "INDEX.MJS", 1), strings.Replace(ok, "test.mjs", "../bad", 1), strings.Replace(ok, "Check it", "", 1)} {
		if _, err := parseProposal(raw, 2); !errors.Is(err, ErrPlanFailed) {
			t.Errorf("accepted %q", raw)
		}
	}
	if _, err := parseProposal(ok, 3); !errors.Is(err, ErrPlanFailed) {
		t.Fatal("accepted missing task")
	}
}

func TestPromptDoesNotCopySiblingInstructions(t *testing.T) {
	task := Task{Title: "Logic", Filename: "index.mjs", Instruction: "Use named exports", Path: "/data/projects/abc/index.mjs"}
	p := Project{Title: "Slug", Goal: "Export slugify", Tasks: []Task{task, {Title: "Tests", Filename: "test.mjs", Instruction: "private note", BotID: "private bot id"}}}
	prompt := p.Prompt(task, "Handle case")
	for _, expected := range []string{task.Path, task.Instruction, "test.mjs", p.Goal, "Handle case"} {
		if !strings.Contains(prompt, expected) {
			t.Errorf("prompt missing %q", expected)
		}
	}
	if !strings.Contains(prompt, "\n"+task.Path+"\n") || !strings.HasSuffix(prompt, "\n"+task.Path) || strings.Contains(prompt, task.Path+".") {
		t.Fatal("the exact file path must be on its own line without trailing punctuation")
	}
	if strings.Contains(prompt, "private") {
		t.Fatal("sibling context leaked")
	}
}

func TestOutputIsExactBoundedText(t *testing.T) {
	for _, bad := range [][]byte{nil, []byte(" \n"), {0xff}, {'a', 0, 'b'}, bytes.Repeat([]byte("a"), MaxFileBytes+1)} {
		var out Output
		if err := out.Read(bytes.NewReader(bad)); !errors.Is(err, ErrFileInvalid) || out.Content != "" || out.SHA256 != "" {
			t.Errorf("accepted invalid output (%d bytes), err=%v", len(bad), err)
		}
	}
	for _, text := range []string{"abc", "  源码\r\n", strings.Repeat("a", MaxFileBytes)} {
		var out Output
		if err := out.Read(strings.NewReader(text)); err != nil || out.Content != text || out.Size != len(text) || len(out.SHA256) != 64 {
			t.Fatalf("output %d: %v", len(text), err)
		}
		if text == "abc" && out.SHA256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
			t.Fatalf("unexpected digest %s", out.SHA256)
		}
	}
}
