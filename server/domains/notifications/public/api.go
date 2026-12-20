package public

import (
	"context"
	"regexp"
	"time"
	"uuid"
)

// Canonical built-in preference channel, notification categories, opt-out policies,
// severities, read-state filters, and inbox creation outcomes.
const (
	// ChannelInApp is the built-in OSS preference channel controlling personal in-app inbox delivery.
	ChannelInApp Channel = "in_app"

	// CategorySecurity classifies required account security notices.
	CategorySecurity Category = "SECURITY"
	// CategoryServiceMandatory classifies non-opt-outable service lifecycle notices.
	CategoryServiceMandatory Category = "SERVICE_MANDATORY"
	// CategoryAccount classifies configurable account lifecycle and profile notifications.
	CategoryAccount Category = "ACCOUNT"
	// CategoryTenant classifies configurable tenant collaboration notifications.
	CategoryTenant Category = "TENANT"
	// CategorySystem classifies configurable system-wide platform notices.
	CategorySystem Category = "SYSTEM"
	// CategoryOperational classifies configurable operational digest notifications.
	CategoryOperational Category = "OPERATIONAL"

	// OptOutRequired marks categories that recipients cannot disable on any channel.
	OptOutRequired OptOutPolicy = "REQUIRED"
	// OptOutConfigurable marks categories that recipients may toggle per scope and channel.
	OptOutConfigurable OptOutPolicy = "CONFIGURABLE"

	// SeverityInfo represents informational inbox items.
	SeverityInfo Severity = "INFO"
	// SeverityWarning represents cautionary inbox items.
	SeverityWarning Severity = "WARNING"
	// SeverityCritical represents urgent security or service-impacting inbox items.
	SeverityCritical Severity = "CRITICAL"

	// ReadStateAll returns both read and unread inbox items.
	ReadStateAll ReadStateFilter = "ALL"
	// ReadStateUnread returns only unread inbox items (read_at IS NULL).
	ReadStateUnread ReadStateFilter = "UNREAD"
	// ReadStateRead returns only read inbox items (read_at IS NOT NULL).
	ReadStateRead ReadStateFilter = "READ"

	// InboxOutcomeCreated reports that a new inbox row was persisted.
	InboxOutcomeCreated CreateInboxOutcome = "CREATED"
	// InboxOutcomeDeduplicated reports that an existing row with the same DedupKey was returned.
	InboxOutcomeDeduplicated CreateInboxOutcome = "DEDUPLICATED"
	// InboxOutcomeSkippedByPreference reports that the recipient disabled in_app delivery for this category.
	InboxOutcomeSkippedByPreference CreateInboxOutcome = "SKIPPED_BY_PREFERENCE"
)

var (
	categoryPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)
	channelPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)
)

// Channel identifies a delivery channel registered in the 4NF notification preference system.
type Channel string

// Category classifies notification preference policies and inbox items.
// Authoritative opt-out policy is declared exclusively in spi.CategoryRegistry.
type Category string

// OptOutPolicy declares whether recipients are required to receive a category or may configure it.
type OptOutPolicy string

// Severity classifies visual urgency for personal inbox items.
type Severity string

// ReadStateFilter selects which read states to include when listing personal inbox items.
type ReadStateFilter string

// CreateInboxOutcome explicitly distinguishes newly created, deduplicated, and preference-skipped inbox writes.
type CreateInboxOutcome string

// CreateInboxItemInput carries validated fields to create a pre-rendered personal in-app inbox item.
// Opt-out enforcement is governed exclusively by Category's registered OptOutPolicy in spi.CategoryRegistry.
type CreateInboxItemInput struct {
	// RecipientUserID identifies the target user inbox.
	RecipientUserID uuid.UUID
	// ScopeTenantID optionally links the inbox item to a tenant (nil for account-global scope).
	ScopeTenantID *uuid.UUID
	// Category classifies the inbox item for filtering and preference enforcement.
	Category Category
	// DedupKey optionally guarantees at-most-once inbox creation per recipient.
	DedupKey string
	// Severity indicates display urgency (must be explicitly set to a valid Severity).
	Severity Severity
	// Locale records the rendered BCP-47 language of Title and Body.
	Locale string
	// Title is the rendered headline shown in the inbox list.
	Title string
	// Body is the rendered message body shown in the inbox detail view.
	Body string
	// ActionPath is an optional relative application path linked from the item.
	ActionPath string
}

// CreateTemplatedInboxInput aliases CreateTemplatedInboxItemInput for concise caller usage.
type CreateTemplatedInboxInput = CreateTemplatedInboxItemInput

// CreateTemplatedInboxItemInput carries strongly-typed payload fields rendered at write time for the target locale.
// Opt-out enforcement is governed exclusively by Category's registered OptOutPolicy in spi.CategoryRegistry.
type CreateTemplatedInboxItemInput struct {
	// RecipientUserID identifies the target user inbox.
	RecipientUserID uuid.UUID
	// ScopeTenantID optionally links the inbox item to a tenant (nil for account-global scope).
	ScopeTenantID *uuid.UUID
	// Category classifies the inbox item for filtering and preference enforcement.
	Category Category
	// DedupKey optionally guarantees at-most-once inbox creation per recipient.
	DedupKey string
	// Severity indicates display urgency (must be explicitly set to a valid Severity).
	Severity Severity
	// Locale optionally overrides the recipient's persisted user locale for the write-time snapshot
	// (when empty, CreateTemplatedInboxItem resolves the recipient's profile locale outside the write tx;
	// CreateTemplatedInboxItemInTx falls back to DefaultLocale to stay transaction-safe).
	Locale string
	// ActionPath is an optional relative application path linked from the item.
	ActionPath string
	// Payload holds the strongly-typed template data rendered at write time.
	Payload InboxTemplatePayload
}

// InboxItem represents a personal notification row in public.notif_inbox_items.
type InboxItem struct {
	// ID is the typed identifier of the inbox item.
	ID InboxItemID
	// RecipientUserID identifies the owning recipient user.
	RecipientUserID uuid.UUID
	// ScopeTenantID optionally identifies the associated tenant (nil for account-global scope).
	ScopeTenantID *uuid.UUID
	// Category classifies the inbox notification.
	Category Category
	// Severity indicates display urgency.
	Severity Severity
	// Locale records the BCP-47 locale of Title and Body.
	Locale string
	// Title is the rendered headline.
	Title string
	// Body is the rendered message text.
	Body string
	// ActionPath is an optional relative navigation path (empty when absent).
	ActionPath string
	// CreatedAt records when the item was created in UTC.
	CreatedAt time.Time
	// ReadAt records when the recipient marked the item as read, if ever.
	ReadAt *time.Time
}

// CreateInboxItemResult explicitly reports the outcome of an inbox write without zero-value sentinels.
type CreateInboxItemResult struct {
	// Outcome classifies whether the item was newly created, deduplicated, or skipped by preference.
	Outcome CreateInboxOutcome
	// Item holds the created or deduplicated inbox item; nil when Outcome is InboxOutcomeSkippedByPreference.
	Item *InboxItem
}

// ListInboxItemsParams defines filter and keyset pagination options for personal inbox queries.
type ListInboxItemsParams struct {
	// RecipientUserID identifies whose inbox to list.
	RecipientUserID uuid.UUID
	// ScopeTenantID optionally filters items to one tenant.
	ScopeTenantID *uuid.UUID
	// ReadState filters items by read state (defaults to ReadStateAll when empty).
	ReadState ReadStateFilter
	// Categories optionally filters items to the specified categories.
	Categories []Category
	// Severities optionally filters items to the specified severity levels.
	Severities []Severity
	// PageSize caps the maximum number of returned items.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// InboxItemPage carries a keyset-paginated slice of personal inbox items.
type InboxItemPage struct {
	// Items holds the returned personal inbox items for this page.
	Items []InboxItem
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// InAppWriter writes personal in-app inbox items for upstream domain consumers.
type InAppWriter interface {
	// CreateInboxItem persists a pre-rendered personal inbox item.
	CreateInboxItem(ctx context.Context, in CreateInboxItemInput) (CreateInboxItemResult, error)
	// CreateTemplatedInboxItem renders a localized template payload and persists the resulting inbox item.
	CreateTemplatedInboxItem(ctx context.Context, in CreateTemplatedInboxItemInput) (CreateInboxItemResult, error)
}

// ChannelPreferenceEntry represents one persisted 4NF atomic preference row in public.notif_preferences.
type ChannelPreferenceEntry struct {
	// ID uniquely identifies this persisted preference row.
	ID uuid.UUID
	// UserID identifies the user owning this preference override.
	UserID uuid.UUID
	// ScopeTenantID identifies the optional tenant scope (nil for account-global scope).
	ScopeTenantID *uuid.UUID
	// Category identifies the configurable notification category.
	Category Category
	// Channel identifies the delivery channel controlled by this row.
	Channel Channel
	// Enabled records the explicit enabled override for (UserID, ScopeTenantID, Category, Channel).
	Enabled bool
	// UpdatedAt records when this preference override was last updated in UTC.
	UpdatedAt time.Time
}

// ChannelPreferenceView describes the effective toggle, default, and inheritance status of one channel.
type ChannelPreferenceView struct {
	// Channel is the canonical lowercase delivery channel key.
	Channel Channel
	// Enabled reports the resolved effective toggle after tenant -> global -> category default inheritance.
	Enabled bool
	// DefaultEnabled reports the registered category default for this channel.
	DefaultEnabled bool
	// Inherited reports whether this channel inherits from a broader scope or default (no override at requested scope).
	Inherited bool
	// UpdatedAt records the timestamp of the effective persisted override, or nil when using the category default.
	UpdatedAt *time.Time
}

// CategoryPreferenceView pairs a registered category's opt-out policy with its per-channel preferences.
type CategoryPreferenceView struct {
	// Category is the canonical uppercase notification category identifier.
	Category Category
	// OptOutPolicy declares whether recipients are required to receive this category or may configure it.
	OptOutPolicy OptOutPolicy
	// ScopeTenantID identifies the requested tenant scope (nil for account-global scope).
	ScopeTenantID *uuid.UUID
	// Channels lists effective preference views for every registered channel in deterministic order.
	Channels []ChannelPreferenceView
}

// ChannelPreferencePatch atomically sets or resets a single (Category, Channel) override.
// Exactly one of Enabled (non-nil) or ResetToDefault (true) must be specified.
type ChannelPreferencePatch struct {
	// Category identifies the configurable category to modify.
	Category Category
	// Channel identifies the registered delivery channel to modify.
	Channel Channel
	// Enabled sets an explicit boolean override when non-nil (mutually exclusive with ResetToDefault).
	Enabled *bool
	// ResetToDefault removes any explicit override at the requested scope when true (mutually exclusive with Enabled).
	ResetToDefault bool
}

// PreferenceReader resolves effective per-channel preferences across tenant -> global -> default inheritance
// without exposing cross-schema SQL to external channel extensions.
type PreferenceReader interface {
	// IsChannelEnabled reports whether channel is effectively enabled for (userID, scopeTenantID, category).
	IsChannelEnabled(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID, category Category, channel Channel) (bool, error)
}

// ChannelPreferenceWriter atomically updates a single 4NF channel preference row without affecting other channels.
type ChannelPreferenceWriter interface {
	// SetChannelEnabled persists an explicit enabled state for (userID, scopeTenantID, category, channel).
	SetChannelEnabled(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID, category Category, channel Channel, enabled bool) error
}

// ValidChannel reports whether ch matches the open-set lowercase preference channel format.
func ValidChannel(ch Channel) bool {
	return channelPattern.MatchString(string(ch))
}

// Valid reports whether ch matches the open-set lowercase preference channel format.
func (ch Channel) Valid() bool {
	return ValidChannel(ch)
}

// ValidCategory reports whether c matches the open-set uppercase notification category format.
func ValidCategory(c Category) bool {
	return categoryPattern.MatchString(string(c))
}

// Valid reports whether c matches the open-set uppercase notification category format.
func (c Category) Valid() bool {
	return ValidCategory(c)
}

// Valid reports whether p is a recognized OptOutPolicy.
func (p OptOutPolicy) Valid() bool {
	switch p {
	case OptOutRequired, OptOutConfigurable:
		return true
	default:
		return false
	}
}

// Valid reports whether s is a recognized Severity level.
func (s Severity) Valid() bool {
	switch s {
	case SeverityInfo, SeverityWarning, SeverityCritical:
		return true
	default:
		return false
	}
}

// Valid reports whether f is a recognized ReadStateFilter.
func (f ReadStateFilter) Valid() bool {
	switch f {
	case ReadStateAll, ReadStateUnread, ReadStateRead:
		return true
	default:
		return false
	}
}
