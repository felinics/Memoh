// Package iamtest provides thread-safe in-memory fakes, fixtures, and stubs for IAM unit tests.
package iamtest

import (
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
)

const defaultTestLocale = "en"

// DefaultNow returns a deterministic UTC timestamp suitable for IAM unit tests.
func DefaultNow() time.Time {
	return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
}

// NewTestUser constructs an active customer User fixture with sensible defaults.
func NewTestUser(opts ...func(*public.User)) public.User {
	now := DefaultNow()
	u := public.User{
		ID:              public.NewUserID(),
		Email:           "alice@example.com",
		EmailNormalized: "alice@example.com",
		DisplayName:     "Alice",
		Status:          public.UserActive,
		Locale:          defaultTestLocale,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	for _, opt := range opts {
		opt(&u)
	}
	if u.EmailNormalized == "" && u.Email != "" {
		u.EmailNormalized = strings.ToLower(strings.TrimSpace(u.Email))
	}
	if u.Status == public.UserDeletedTombstone {
		u.Handle = ""
	} else if u.Handle == "" {
		u.Handle = strings.ReplaceAll(u.ID.UUID().String(), "-", "")
	}
	return u
}

// NewTestTenant constructs an active Tenant fixture owned by ownerID.
func NewTestTenant(ownerID public.UserID, opts ...func(*public.Tenant)) public.Tenant {
	now := DefaultNow()
	t := public.Tenant{
		ID:          public.NewTenantID(),
		Slug:        "acme-tenant",
		DisplayName: "Acme Tenant",
		CreatedBy:   ownerID,
		Status:      public.TenantActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	for _, opt := range opts {
		opt(&t)
	}
	return t
}

// NewTestSession constructs an active browser Session fixture for userID.
func NewTestSession(userID public.UserID, opts ...func(*public.Session)) public.Session {
	now := DefaultNow()
	s := public.Session{
		ID:        uuid.NewV4(),
		UserID:    userID,
		CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}
	for _, opt := range opts {
		opt(&s)
	}
	return s
}

// NewTestPAT constructs an active live-environment PersonalAccessToken fixture for userID.
func NewTestPAT(userID public.UserID, opts ...func(*public.PersonalAccessToken)) public.PersonalAccessToken {
	now := DefaultNow()
	//nolint:gosec // G101: synthetic test token prefix, not a real credential.
	p := public.PersonalAccessToken{
		ID:          uuid.NewV7(),
		UserID:      userID,
		Name:        "cli-token",
		TokenPrefix: "mc_pat_live_demo",
		Environment: public.EnvLive,
		CreatedAt:   now,
		ExpiresAt:   now.Add(24 * time.Hour),
	}
	for _, opt := range opts {
		opt(&p)
	}
	return p
}
