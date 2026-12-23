package seedlib

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
)

const (
	// DefaultRichInboxItems is the default rich-profile count of personal inbox items.
	DefaultRichInboxItems = 28

	minFounderRichInboxItems = 12
	maxPrefUsers             = 20
)

// NotificationsOptions customizes personal inbox fixture copy while keeping schema and IDs identical.
type NotificationsOptions struct {
	// SignInAccountLabel overrides the account label in the security sign-in inbox fixture.
	SignInAccountLabel string
	// SkipCustomerOIDC avoids referencing the generic "oidc" provider in seeded security alert inbox copy.
	SkipCustomerOIDC bool
}

// NotificationsSummary reports the row counts seeded across OSS personal inbox and 4NF preference tables.
type NotificationsSummary struct {
	// InboxItems is the count of seeded personal inbox notification items.
	InboxItems int
	// Preferences is the count of seeded 4NF user notification preference rows.
	Preferences int
}

type inboxTemplate struct {
	category   notifpub.Category
	severity   notifpub.Severity
	title      string
	body       string
	actionPath string
	scoped     bool
	templateID string
	alertKind  notifpub.SecurityAlertKind
}

type inboxAssignment struct {
	recipient SeededUser
	tenantID  *uuid.UUID
	seq       int
}

type prefRow struct {
	id          uuid.UUID
	scopeTenant *uuid.UUID
	category    notifpub.Category
	channel     notifpub.Channel
	enabled     bool
}

// SeedNotificationFixtures idempotently populates parameterized OSS personal inbox items and
// 4NF preferences distributed across active users and their active tenants.
func SeedNotificationFixtures(
	ctx context.Context,
	conns Conns,
	spec CoreSpec,
	iamRes IAMSummary,
	now time.Time,
	opts NotificationsOptions,
) (NotificationsSummary, error) {
	if spec.Volumes.InboxItems <= 0 {
		return NotificationsSummary{}, nil
	}
	refNow, err := spec.ReferenceTime(now)
	if err != nil {
		return NotificationsSummary{}, err
	}
	var summary NotificationsSummary
	if err := seedNotifAppRows(ctx, conns.App, spec, iamRes, refNow.UTC().Truncate(time.Minute), opts, &summary); err != nil {
		return NotificationsSummary{}, err
	}
	return summary, nil
}

func seedNotifAppRows(
	ctx context.Context,
	appConn *pgx.Conn,
	spec CoreSpec,
	iamRes IAMSummary,
	refNow time.Time,
	opts NotificationsOptions,
	summary *NotificationsSummary,
) error {
	tx, err := appConn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin notif app tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	gen := NewGenerator(spec.Seed)
	recipients := activeNotificationRecipients(iamRes)
	if len(recipients) == 0 {
		return nil
	}
	userTenants := indexUserTenantsFromSummary(iamRes)

	inboxCount, err := insertInboxItems(ctx, tx, gen, spec.Volumes.InboxItems, recipients, userTenants, refNow, opts)
	if err != nil {
		return err
	}
	prefCount, err := insertNotificationPreferences(ctx, tx, gen, recipients, iamRes.DevTenantID, refNow)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit notif app tx: %w", err)
	}
	summary.InboxItems = inboxCount
	summary.Preferences = prefCount
	return nil
}

func insertInboxItems(
	ctx context.Context,
	tx pgx.Tx,
	gen *Generator,
	total int,
	recipients []SeededUser,
	userTenants map[uuid.UUID][]uuid.UUID,
	refNow time.Time,
	opts NotificationsOptions,
) (int, error) {
	templates := buildInboxTemplates(opts.SignInAccountLabel, opts.SkipCustomerOIDC)
	assignments := planInboxAssignments(total, recipients, userTenants)
	var currentActor uuid.UUID
	for i, item := range assignments {
		if item.recipient.ID != currentActor {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, item.recipient.ID.String()); err != nil {
				return 0, fmt.Errorf("set notif actor rls scope %s: %w", item.recipient.Email, err)
			}
			currentActor = item.recipient.ID
		}
		if err := insertSingleInboxItem(ctx, tx, gen, i, total, item, templates[i%len(templates)], refNow); err != nil {
			return 0, err
		}
	}
	return len(assignments), nil
}

func insertSingleInboxItem(
	ctx context.Context,
	tx pgx.Tx,
	gen *Generator,
	i, total int,
	item inboxAssignment,
	tpl inboxTemplate,
	refNow time.Time,
) error {
	id := anchorOrGenUUID(gen, 0x500, item.seq, "inbox-item", strconv.Itoa(item.seq))
	ageMinutes := 20 + (i*14*24*60)/max(total, 1)
	createdAt := MaxTime(
		item.recipient.CreatedAt,
		ClampBefore(
			MaxTime(refNow.Add(-time.Duration(ageMinutes)*time.Minute), item.recipient.CreatedAt.Add(time.Minute)),
			refNow.Add(-5*time.Minute),
		),
	)
	var scopeTenant *uuid.UUID
	if tpl.scoped && item.tenantID != nil {
		tid := *item.tenantID
		scopeTenant = &tid
	}
	var readAt *time.Time
	if i%5 == 0 || i%5 == 3 {
		if rt := MinTime(createdAt.Add(15*time.Minute), refNow.Add(-time.Minute)); rt.After(createdAt) {
			readAt = &rt
		}
	}
	title := fmt.Sprintf("%s (#%02d)", tpl.title, item.seq)
	var tplID *string
	var tplParams []byte
	if tpl.templateID != "" {
		raw, err := marshalInboxTemplateParams(tpl, title, tpl.body, createdAt)
		if err != nil {
			return fmt.Errorf("marshal inbox template params %d: %w", item.seq, err)
		}
		tid := tpl.templateID
		tplID = &tid
		tplParams = raw
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.notif_inbox_items
			(id, created_at, recipient_user_id, scope_tenant_id, category, severity, locale, title, body, template_id, template_params, action_path, read_at, dedup_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT DO NOTHING`,
		id, createdAt, item.recipient.ID, scopeTenant, string(tpl.category), string(tpl.severity),
		LocaleEnUS, title, tpl.body, tplID, tplParams, resolveInboxActionPath(tpl.actionPath, scopeTenant), readAt, fmt.Sprintf("seed-inbox-%04d", item.seq),
	); err != nil {
		return fmt.Errorf("insert inbox item %d: %w", item.seq, err)
	}
	return nil
}

func marshalInboxTemplateParams(tpl inboxTemplate, title, body string, createdAt time.Time) ([]byte, error) {
	switch tpl.templateID {
	case notifpub.TemplateInboxSecurityAlertV1:
		provider := ""
		if tpl.alertKind == notifpub.SecurityAlertOAuthLinked {
			provider = providerOIDC
		}
		payload := notifpub.SecurityAlertInboxPayload{
			AlertKind:     tpl.alertKind,
			Provider:      provider,
			OccurredAtUTC: createdAt.UTC().Format(time.RFC3339),
		}
		return json.Marshal(payload)
	case notifpub.TemplateInboxSystemNoticeV1:
		payload := notifpub.SystemNoticeInboxPayload{
			Title: title,
			Body:  body,
		}
		return json.Marshal(payload)
	default:
		return nil, nil
	}
}

func resolveInboxActionPath(base string, scopeTenant *uuid.UUID) string {
	if scopeTenant == nil {
		return base
	}
	tenantParam := "team_id=" + iampub.FormatTenantID(*scopeTenant)
	if base == "/settings/team" {
		return base + "?" + tenantParam
	}
	if base == "/settings/team?focus=team.members" {
		return base + "&" + tenantParam
	}
	return base
}

func insertNotificationPreferences(
	ctx context.Context,
	tx pgx.Tx,
	gen *Generator,
	recipients []SeededUser,
	devTenantID uuid.UUID,
	refNow time.Time,
) (int, error) {
	count := 0
	limit := min(len(recipients), maxPrefUsers)
	for i := range limit {
		u := recipients[i]
		if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, u.ID.String()); err != nil {
			return 0, fmt.Errorf("set notif pref actor rls scope %s: %w", u.Email, err)
		}
		rows := buildUserPreferenceRows(gen, u, i, devTenantID)
		for _, p := range rows {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.notif_preferences (id, user_id, scope_tenant_id, category, channel, enabled, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (user_id, scope_tenant_id, category, channel) DO NOTHING`,
				p.id, u.ID, p.scopeTenant, string(p.category), string(p.channel), p.enabled, refNow,
			); err != nil {
				return 0, fmt.Errorf("insert notification preference %s/%s: %w", p.category, p.channel, err)
			}
			count++
		}
	}
	return count, nil
}

func buildUserPreferenceRows(
	gen *Generator,
	u SeededUser,
	userIdx int,
	devTenantID uuid.UUID,
) []prefRow {
	if userIdx == 0 {
		tenant := devTenantID
		// Exercise 4NF inheritance with a non-redundant tenant override: global OPERATIONAL=false, memoh-dev OPERATIONAL=true.
		return []prefRow{
			{anchorOrGenUUID(gen, 0x550, 1, "notif-pref", "founder-tenant"), nil, notifpub.CategoryTenant, notifpub.ChannelInApp, true},
			{anchorOrGenUUID(gen, 0x550, 2, "notif-pref", "founder-op"), nil, notifpub.CategoryOperational, notifpub.ChannelInApp, false},
			{anchorOrGenUUID(gen, 0x550, 3, "notif-pref", "founder-devteam"), &tenant, notifpub.CategoryOperational, notifpub.ChannelInApp, true},
		}
	}
	return []prefRow{
		{gen.UUID("notif-pref", u.Email+":tenant"), nil, notifpub.CategoryTenant, notifpub.ChannelInApp, userIdx%2 == 0},
		{gen.UUID("notif-pref", u.Email+":op"), nil, notifpub.CategoryOperational, notifpub.ChannelInApp, userIdx%3 != 0},
		{gen.UUID("notif-pref", u.Email+":account"), nil, notifpub.CategoryAccount, notifpub.ChannelInApp, userIdx%4 != 0},
	}
}

func buildInboxTemplates(accountLabel string, skipCustomerOIDC bool) []inboxTemplate {
	if accountLabel == "" {
		accountLabel = "Memoh"
	}
	secTemplate := inboxTemplate{
		category:   notifpub.CategorySecurity,
		severity:   notifpub.SeverityCritical,
		title:      "Security alert on your " + accountLabel + " account",
		body:       "Linked external OAuth provider (oidc). If this was not you, revoke active sessions immediately.",
		actionPath: "/settings/account?tab=security",
		templateID: notifpub.TemplateInboxSecurityAlertV1,
		alertKind:  notifpub.SecurityAlertOAuthLinked,
	}
	if skipCustomerOIDC {
		secTemplate.body = "New sign-in detected on your " + accountLabel + " account. If this was not you, revoke active sessions immediately."
		secTemplate.alertKind = notifpub.SecurityAlertNewDeviceLogin
	}
	return []inboxTemplate{
		secTemplate,
		{
			category:   notifpub.CategoryTenant,
			severity:   notifpub.SeverityInfo,
			title:      "Team member joined",
			body:       "A teammate accepted an invitation to your team.",
			actionPath: "/settings/team?focus=team.members",
			scoped:     true,
		},
		{
			category:   notifpub.CategorySystem,
			severity:   notifpub.SeverityWarning,
			title:      "Scheduled maintenance window",
			body:       "Planned PostgreSQL storage maintenance starts this Sunday at 02:00 UTC.",
			actionPath: "/settings/about",
			templateID: notifpub.TemplateInboxSystemNoticeV1,
		},
		{
			category:   notifpub.CategoryOperational,
			severity:   notifpub.SeverityInfo,
			title:      "Weekly team digest",
			body:       "Your team completed 42 sessions with 99.98% uptime this week.",
			actionPath: "/settings/team",
			scoped:     true,
		},
		{
			category:   notifpub.CategoryAccount,
			severity:   notifpub.SeverityWarning,
			title:      "Personal access token expiring soon",
			body:       "Rotate long-lived developer tokens periodically.",
			actionPath: "/settings/account?tab=tokens",
		},
		{
			category:   notifpub.CategoryServiceMandatory,
			severity:   notifpub.SeverityCritical,
			title:      "Team policy update",
			body:       "Security session settings were reviewed for your team.",
			actionPath: "/settings/account?tab=security",
			scoped:     true,
		},
	}
}

func planInboxAssignments(total int, recipients []SeededUser, userTenants map[uuid.UUID][]uuid.UUID) []inboxAssignment {
	assignments := make([]inboxAssignment, 0, total)
	founderShare := computeFounderInboxShare(total, len(recipients))
	seq := 1
	for range founderShare {
		assignments = append(assignments, makeInboxAssignment(recipients[0], userTenants, seq))
		seq++
	}
	others := recipients[1:]
	for i := range total - founderShare {
		u := others[i%len(others)]
		assignments = append(assignments, makeInboxAssignment(u, userTenants, seq))
		seq++
	}
	return assignments
}

func computeFounderInboxShare(total, recipientCount int) int {
	if recipientCount <= 1 || total <= 1 {
		return total
	}
	if total >= minFounderRichInboxItems+6 {
		share := max(minFounderRichInboxItems, total/3)
		return min(share, total-min(recipientCount-1, total/2))
	}
	return max(1, total/2)
}

func makeInboxAssignment(u SeededUser, userTenants map[uuid.UUID][]uuid.UUID, seq int) inboxAssignment {
	var tenantPtr *uuid.UUID
	if tenants := userTenants[u.ID]; len(tenants) > 0 {
		tid := tenants[(seq-1)%len(tenants)]
		tenantPtr = &tid
	}
	return inboxAssignment{recipient: u, tenantID: tenantPtr, seq: seq}
}

func activeNotificationRecipients(iamRes IAMSummary) []SeededUser {
	recipients := make([]SeededUser, 0, len(iamRes.UsersList))
	for _, u := range iamRes.UsersList {
		if u.Status == StatusActive {
			recipients = append(recipients, u)
		}
	}
	return recipients
}

func indexUserTenantsFromSummary(iamRes IAMSummary) map[uuid.UUID][]uuid.UUID {
	out := make(map[uuid.UUID][]uuid.UUID, len(iamRes.UsersList))
	for _, tm := range iamRes.TenantsList {
		if tm.Status != StatusActive || tm.Suspended {
			continue
		}
		for _, mid := range tm.MemberIDs {
			out[mid] = append(out[mid], tm.ID)
		}
	}
	return out
}
