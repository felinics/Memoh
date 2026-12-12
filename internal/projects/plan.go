// Package projects coordinates parallel assignments across independent bot
// workspaces. A project is an index of ordinary sessions, not a second runner.
package projects

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
)

const (
	MaxTasks         = 6
	MaxFileBytes     = 1 << 20
	StateUnavailable = "unavailable"
	StateReady       = "ready"
)

var (
	ErrPlanConflict = errors.New("project request already used for a different plan")
	ErrFileInvalid  = errors.New("project output must be a non-empty UTF-8 file up to 1 MiB")
	outputName      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$`)
	deviceName      = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)`)
)

type Plan struct {
	RequestID string       `json:"request_id" validate:"required" format:"uuid"`
	Title     string       `json:"title" validate:"required" maxlength:"100"`
	Goal      string       `json:"goal" validate:"required" maxlength:"8000"`
	Tasks     []Assignment `json:"tasks" validate:"required"`
}

type Assignment struct {
	Deliverable
	BotID      string `json:"bot_id" validate:"required" format:"uuid"`
	BotAgentID string `json:"bot_agent_id,omitempty" format:"uuid"`
	// Resolved by the server from the bot agent, never from client metadata.
	Runtime string `json:"-"`
}

type Deliverable struct {
	Title       string `json:"title" validate:"required" maxlength:"80"`
	Instruction string `json:"instruction" validate:"required" maxlength:"4000"`
	Filename    string `json:"filename" validate:"required" maxlength:"80"`
}

type Summary struct {
	ID        string    `json:"id" validate:"required"`
	Title     string    `json:"title" validate:"required"`
	TaskCount int32     `json:"task_count" validate:"required"`
	Archived  bool      `json:"archived" validate:"required"`
	CreatedAt time.Time `json:"created_at" validate:"required"`
}

type Page struct {
	Items []Summary `json:"items" validate:"required"`
	Next  string    `json:"next,omitempty"`
}

type Project struct {
	ID        string    `json:"id" validate:"required"`
	Title     string    `json:"title" validate:"required"`
	Goal      string    `json:"goal" validate:"required"`
	Archived  bool      `json:"archived" validate:"required"`
	CreatedAt time.Time `json:"created_at" validate:"required"`
	Tasks     []Task    `json:"tasks" validate:"required"`
	TeamID    string    `json:"-"`
}

// The plan belongs to the caller. Live details, bot and session identifiers
// are omitted if the session disappears or workspace access is revoked.
type Task struct {
	Title       string     `json:"title" validate:"required"`
	Instruction string     `json:"instruction" validate:"required"`
	Filename    string     `json:"filename" validate:"required"`
	Path        string     `json:"path" validate:"required"`
	State       string     `json:"state" validate:"required"`
	BotID       string     `json:"bot_id,omitempty"`
	BotAgentID  string     `json:"bot_agent_id,omitempty"`
	Runtime     string     `json:"runtime,omitempty"`
	SessionID   string     `json:"session_id,omitempty"`
	RunID       string     `json:"run_id,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Stopping    bool       `json:"stopping" validate:"required"`
	ErrorCode   string     `json:"error_code,omitempty"`
	ActiveTool  string     `json:"active_tool,omitempty"`
}

func (p *Project) TaskBySession(id string) *Task {
	for i := range p.Tasks {
		if id != "" && p.Tasks[i].SessionID == id {
			return &p.Tasks[i]
		}
	}
	return nil
}

func (t Task) Active() bool { return ledger.State(t.State).Active() }

type ValidationError struct {
	Field string
}

func (e *ValidationError) Error() string { return "invalid project field: " + e.Field }

// Normalize validates the incoming plan once, before any session is created.
// A flat, portable filename also serves as the archive entry name. Reject
// case-insensitive collisions so extraction on macOS and Windows is lossless.
func (p *Plan) Normalize() *ValidationError {
	if !normalizeID(&p.RequestID) {
		return &ValidationError{Field: "request_id"}
	}
	if !normalizeText(&p.Title, 100) {
		return &ValidationError{Field: "title"}
	}
	if !normalizeText(&p.Goal, 8000) {
		return &ValidationError{Field: "goal"}
	}
	if len(p.Tasks) < 2 || len(p.Tasks) > MaxTasks {
		return &ValidationError{Field: "tasks"}
	}
	bots, files := map[string]bool{}, map[string]bool{}
	for i := range p.Tasks {
		t := &p.Tasks[i]
		if !normalizeID(&t.BotID) || bots[t.BotID] {
			return &ValidationError{Field: "tasks.bot_id"}
		}
		bots[t.BotID] = true
		if t.BotAgentID != "" && !normalizeID(&t.BotAgentID) {
			return &ValidationError{Field: "tasks.bot_agent_id"}
		}
		if invalid := t.normalize(files); invalid != nil {
			return invalid
		}
	}
	return nil
}

func (t *Deliverable) normalize(files map[string]bool) *ValidationError {
	if !normalizeText(&t.Title, 80) {
		return &ValidationError{Field: "tasks.title"}
	}
	if !normalizeText(&t.Instruction, 4000) {
		return &ValidationError{Field: "tasks.instruction"}
	}
	t.Filename = strings.TrimSpace(t.Filename)
	key := strings.ToLower(t.Filename)
	if !outputName.MatchString(t.Filename) || strings.HasSuffix(key, ".") || deviceName.MatchString(key) || files[key] {
		return &ValidationError{Field: "tasks.filename"}
	}
	files[key] = true
	return nil
}

func normalizeText(text *string, limit int) bool {
	*text = strings.TrimSpace(*text)
	return *text != "" && !strings.ContainsRune(*text, 0) && utf8.RuneCountInString(*text) <= limit
}

func normalizeID(s *string) bool {
	id, err := uuid.Parse(strings.TrimSpace(*s))
	if err != nil || id == uuid.Nil {
		return false
	}
	*s = id.String()
	return true
}

func (p Plan) fingerprint() []byte {
	// Only strings and a slice of strings. Runtime is server-resolved.
	encoded, _ := json.Marshal(p)
	digest := sha256.Sum256(encoded)
	return digest[:]
}

// Prompt sends the common goal and the division of outputs. Private task
// instructions and workspace contents never travel to a sibling bot.
func (p Project) Prompt(t Task, revision string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Project: %s\nWrite one file at this exact absolute path:\n%s\nIts parent directory already exists.\n", p.Title, t.Path)
	b.WriteString("This is parallel, specification-first work. The other files below are being authored on different computers. They are intentionally absent here. Do not look for them, wait for them or create them. Their absence is expected and does not block writing your file.\n\n")
	fmt.Fprintf(&b, "Shared specification:\n%s\n\nOther computers' outputs (relative names after assembly):\n", p.Goal)
	for _, other := range p.Tasks {
		if other.Filename != t.Filename {
			fmt.Fprintf(&b, "- %s: %s\n", other.Filename, other.Title)
		}
	}
	fmt.Fprintf(&b, "\nYour assignment: %s\n%s\n\n", t.Title, t.Instruction)
	if revision != "" {
		fmt.Fprintf(&b, "Requested revision:\n%s\n\n", revision)
	}
	b.WriteString("Work from the specification alone. For tests and documentation use the specified interface, even if its implementation does not exist yet. Save one non-empty UTF-8 text file (at most 1 MiB) in your native workspace. Keep imports relative. Verify only your file. Do not publish, deploy, include credentials or claim integration tests ran. Report actual checks or blockers briefly in the user's language.\n")
	fmt.Fprintf(&b, "Create or update the actual file before replying. A code block in chat does not save a file. Save to exactly:\n%s", t.Path)
	return b.String()
}
