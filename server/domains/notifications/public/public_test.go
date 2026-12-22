package public_test

import (
	"strings"
	"testing"

	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
)

type externalInboxPayload struct{}

func (externalInboxPayload) InboxTemplateID() string { return "inbox.ext.v1" }

func TestChannelsCategoriesAndEnums(t *testing.T) {
	t.Parallel()

	for _, ch := range []notifpub.Channel{notifpub.ChannelInApp, "webhook", "digest_v2"} {
		if !notifpub.ValidChannel(ch) || !ch.Valid() {
			t.Errorf("ValidChannel(%q) = false, want true", ch)
		}
	}
	for _, ch := range []notifpub.Channel{"", "a", "IN_APP", "1chan", "bad-chan", notifpub.Channel(strings.Repeat("c", 33))} {
		if notifpub.ValidChannel(ch) || ch.Valid() {
			t.Errorf("ValidChannel(%q) = true, want false", ch)
		}
	}

	for _, c := range []notifpub.Category{
		notifpub.CategorySecurity, notifpub.CategoryServiceMandatory, notifpub.CategoryAccount,
		notifpub.CategoryTenant, notifpub.CategorySystem, notifpub.CategoryOperational,
		"CUSTOM_EXT",
	} {
		if !notifpub.ValidCategory(c) || !c.Valid() {
			t.Errorf("ValidCategory(%q) = false, want true", c)
		}
	}
	for _, c := range []notifpub.Category{"", "A", "lowercase", "1CAT", "BAD-CAT", notifpub.Category(strings.Repeat("C", 65))} {
		if notifpub.ValidCategory(c) || c.Valid() {
			t.Errorf("ValidCategory(%q) = true, want false", c)
		}
	}

	if !notifpub.OptOutRequired.Valid() || !notifpub.OptOutConfigurable.Valid() || notifpub.OptOutPolicy("OTHER").Valid() {
		t.Fatal("unexpected OptOutPolicy.Valid() results")
	}
	if !notifpub.SeverityInfo.Valid() || !notifpub.SeverityWarning.Valid() || !notifpub.SeverityCritical.Valid() || notifpub.Severity("DEBUG").Valid() {
		t.Fatal("unexpected Severity.Valid() results")
	}
	if !notifpub.ReadStateAll.Valid() || !notifpub.ReadStateUnread.Valid() || !notifpub.ReadStateRead.Valid() || notifpub.ReadStateFilter("OTHER").Valid() {
		t.Fatal("unexpected ReadStateFilter.Valid() results")
	}
}

func TestInboxPayloadIDsAndPreferenceContracts(t *testing.T) {
	t.Parallel()

	var _ notifpub.InboxTemplatePayload = externalInboxPayload{}
	var _ notifpub.InboxTemplatePayload = notifpub.SecurityAlertInboxPayload{}
	var _ notifpub.InboxTemplatePayload = notifpub.SystemNoticeInboxPayload{}

	id := notifpub.NewInboxItemID()
	parsed, err := notifpub.ParseInboxItemID(id.String())
	if err != nil || parsed != id {
		t.Fatalf("ParseInboxItemID(%q) = (%v, %v), want %v", id.String(), parsed, err, id)
	}
	for _, bad := range []string{"", "   ", id.UUID().String(), "ntfi_00000000000000000000000000"} {
		if _, parseErr := notifpub.ParseInboxItemID(bad); parseErr == nil {
			t.Errorf("ParseInboxItemID(%q) succeeded, want error", bad)
		}
	}

	enabled := false
	patch := notifpub.ChannelPreferencePatch{
		Category: notifpub.CategoryTenant,
		Channel:  notifpub.ChannelInApp,
		Enabled:  &enabled,
	}
	if patch.Enabled == nil || *patch.Enabled || patch.ResetToDefault {
		t.Fatalf("unexpected preference patch: %+v", patch)
	}

	templated := notifpub.CreateTemplatedInboxItemInput{
		Category: notifpub.CategorySystem,
		Severity: notifpub.SeverityInfo,
		DedupKey: "sys:notice:1",
		Payload:  externalInboxPayload{},
	}
	if templated.Payload.InboxTemplateID() != "inbox.ext.v1" {
		t.Fatalf("unexpected inbox template ID: %q", templated.Payload.InboxTemplateID())
	}
}
