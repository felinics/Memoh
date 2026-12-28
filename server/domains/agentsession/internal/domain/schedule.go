package domain

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

const (
	ScheduleCreate = "create"
	ScheduleUpdate = "update"
	ScheduleDelete = "delete"
)

var ErrScheduleChange = errors.New("invalid schedule change")

type Schedule struct {
	ID             uuid.UUID
	ConversationID uuid.UUID
	CreatedAt      time.Time
	Description    string
	Message        string
	Time           schedule.ScheduleTime
}

type ScheduleCursor struct {
	TriggerAt time.Time
	ID        uuid.UUID
}

// ScheduleChange cannot change the target of an existing schedule.
type ScheduleChange struct {
	Action      string
	ID          uuid.UUID
	Description *string
	Message     *string
	Trigger     *schedule.Trigger
	Enabled     *bool
}

func (s Schedule) Paused() bool { return s.Time.TriggerAt.IsZero() }

func validScheduleText(s *string) bool {
	return s == nil || utf8.ValidString(*s) && strings.TrimSpace(*s) != "" && !strings.ContainsRune(*s, 0)
}

func (c ScheduleChange) Validate() error {
	if !validScheduleText(c.Message) || !validScheduleText(c.Description) {
		return ErrScheduleChange
	}
	empty := c.Trigger == nil && c.Enabled == nil && c.Message == nil && c.Description == nil
	switch c.Action {
	case ScheduleCreate:
		if c.ID == uuid.Nil() && c.Description != nil && c.Message != nil && c.Trigger != nil && c.Enabled == nil {
			return nil
		}
	case ScheduleUpdate, ScheduleDelete:
		if c.ID != uuid.Nil() && empty == (c.Action == ScheduleDelete) {
			return nil
		}
	}
	return ErrScheduleChange
}
