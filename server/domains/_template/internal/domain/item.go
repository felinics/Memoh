// Package domain defines pure domain entities, invariants, and validation rules for the template domain.
package domain

import (
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// MaxItemNameLen is the maximum allowed rune length for an Item name.
const MaxItemNameLen = 120

// Item is the pure domain aggregate for a team-scoped template resource.
type Item struct {
	ID        public.ItemID
	TeamID    uuid.UUID
	Name      string
	CreatedBy uuid.UUID
	CreatedAt time.Time
}

// NewItem validates invariants and constructs a new team-scoped Item aggregate.
func NewItem(teamID, actorID uuid.UUID, rawName string, now time.Time) (Item, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "invalid template item input")
	if teamID == uuid.Nil() {
		v.Add("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if actorID == uuid.Nil() {
		v.Add("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	name, nameErr := ValidateItemName(rawName)
	if nameErr != nil {
		if ae, ok := errors.AsType[*apperr.Error](nameErr); ok {
			for _, fv := range ae.Violations {
				v.AddViolation(fv)
			}
		} else {
			return Item{}, nameErr
		}
	}
	if err := v.Err(); err != nil {
		return Item{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return Item{
		ID:        public.NewItemID(),
		TeamID:    teamID,
		Name:      name,
		CreatedBy: actorID,
		CreatedAt: now.UTC(),
	}, nil
}

// ValidateItemName normalizes and validates an Item display name against domain invariants.
func ValidateItemName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", apperr.FieldError(public.CodeInvalidInput, "name is required", "name", apperr.ViolationRequired, "name is required")
	}
	if utf8.RuneCountInString(name) > MaxItemNameLen {
		return "", apperr.FieldErrorWithParams(
			public.CodeInvalidInput,
			"name exceeds maximum length",
			"name",
			apperr.ViolationMaxLength,
			"must not exceed maximum length",
			map[string]string{"max": strconv.Itoa(MaxItemNameLen)},
		)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", apperr.FieldError(
				public.CodeInvalidInput,
				"name must not contain control characters",
				"name",
				apperr.ViolationInvalidCharacters,
				"must not contain control characters",
			)
		}
	}
	return name, nil
}

// CheckTeamQuota enforces the per-team item count ceiling before persisting a new Item.
func CheckTeamQuota(existingCount int64, maxItems int) error {
	if maxItems > 0 && existingCount >= int64(maxItems) {
		return apperr.New(apperr.KindResourceExhausted, public.CodeQuotaExceeded, "team item limit reached")
	}
	return nil
}

// ToPublic converts the domain aggregate into its immutable public DTO representation.
func (i Item) ToPublic() public.Item {
	return public.Item{
		ID:        i.ID,
		TeamID:    i.TeamID,
		Name:      i.Name,
		CreatedBy: i.CreatedBy,
		CreatedAt: i.CreatedAt,
	}
}
