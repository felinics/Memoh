package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestOSSKeysetPaginationSeamsPG18(t *testing.T) {
	app := harness.StartOSSApp(
		t,
		harness.WithPlainHTTP(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.LocalPassword.Enabled = true
			cfg.IAM.MaxTenantsPerUser = 0
		}),
	)

	pubIAM := harness.NewPublicClients(app.Public.Client(), app.Public.URL)
	notifCli := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(app.Public.Client(), app.Public.URL))

	alice := provisionTenantViaConnectRPC(
		t, app.Deps.Pool, app.Public.URL, pubIAM,
		"alice-page@example.test", "Alice Page", "alice-base", "Alice Base",
	)
	markSessionStepUpVerified(t, app.Deps.Pool, alice.User.ID)
	bob := provisionTenantViaConnectRPC(
		t, app.Deps.Pool, app.Public.URL, pubIAM,
		"bob-page@example.test", "Bob Page", "bob-base", "Bob Base",
	)

	t.Run("ListMyTenants", func(t *testing.T) {
		runOSSListMyTenantsSeam(t, app, pubIAM, notifCli, alice, bob)
	})
	t.Run("ListTenantMembers", func(t *testing.T) {
		runOSSListTenantMembersSeam(t, app, pubIAM, alice, bob)
	})
	t.Run("ListInboxItems", func(t *testing.T) {
		runOSSListInboxItemsSeam(t, app, pubIAM, notifCli, alice, bob)
	})
}

func runOSSListMyTenantsSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	notifCli notificationsv1connect.NotificationServiceClient,
	alice, bob bootstrappedTenant,
) {
	t.Helper()
	ctx := t.Context()

	suConn := app.Stack.DB.OpenSuperuser(t)
	nextTS := newMonotonicTestClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))

	stampMemberJoinedAt(ctx, t, suConn, alice.Tenant.ID.String(), alice.User.ID.String(), nextTS())
	tenantIDs := []string{alice.Tenant.ID.String()}
	for i := 1; i <= 6; i++ {
		resp, err := pubIAM.CreateTenant(
			customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.CreateTenantRequest{
				Slug:        fmt.Sprintf("alice-seam-%02d", i),
				DisplayName: fmt.Sprintf("Alice Seam %02d", i),
			},
		)
		created := harness.Must(t, resp, err)
		tid := created.GetMembership().GetTenant().GetId()
		stampMemberJoinedAt(ctx, t, suConn, tid, alice.User.ID.String(), nextTS())
		tenantIDs = append(tenantIDs, tid)
	}

	deleteMidID := tenantIDs[3]
	untouched := slices.DeleteFunc(slices.Clone(tenantIDs), func(id string) bool { return id == deleteMidID })

	fetchActive := func(callCtx context.Context, pageSize int32, pageToken string) (harness.SeamPage, error) {
		resp, err := pubIAM.ListMyTenants(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.ListMyTenantsRequest{
				Statuses:  []string{string(iampub.TenantActive)},
				PageSize:  pageSize,
				PageToken: pageToken,
			},
		)
		if err != nil {
			return harness.SeamPage{}, err
		}
		ids := make([]string, 0, len(resp.GetItems()))
		for _, item := range resp.GetItems() {
			ids = append(ids, item.GetTenant().GetId())
		}
		return harness.SeamPage{
			IDs:           ids,
			NextPageToken: resp.GetNextPageToken(),
			PrevPageToken: resp.GetPrevPageToken(),
		}, nil
	}

	fetchLiveCanonical := func(callCtx context.Context) []string {
		resp, err := pubIAM.ListMyTenants(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.ListMyTenantsRequest{
				Statuses: []string{string(iampub.TenantActive)},
				PageSize: 100,
			},
		)
		got := harness.Must(t, resp, err)
		ids := make([]string, 0, len(got.GetItems()))
		for _, item := range got.GetItems() {
			ids = append(ids, item.GetTenant().GetId())
		}
		return ids
	}

	res := harness.RunPaginationSeam(t, harness.PaginationSeamSpec{
		Name:            "OSS/ListMyTenants",
		PageSize:        2,
		MidWalkPageSize: 3,
		UntouchedIDs:    untouched,
		Fetch:           fetchActive,
		OnAfterForwardPage: func(pageNum int, _ harness.SeamPage) {
			if pageNum != 1 {
				return
			}
			// Real runtime-role mutations interleaved between Page 1 and Page 2:
			// 1. Transition a middle ACTIVE tenant to PENDING_DELETION so it drops from the ACTIVE view.
			if _, err := pubIAM.ScheduleTenantDeletion(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, deleteMidID),
				&iamv1.ScheduleTenantDeletionRequest{},
			); err != nil {
				t.Fatalf("interleaved ScheduleTenantDeletion(%s): %v", deleteMidID, err)
			}
			// 2. Insert a brand-new ACTIVE tenant at the tail.
			tailResp, tailErr := pubIAM.CreateTenant(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
				&iamv1.CreateTenantRequest{Slug: "alice-seam-tail", DisplayName: "Alice Seam Tail"},
			)
			if tailErr != nil {
				t.Fatalf("interleaved CreateTenant: %v", tailErr)
			}
			stampMemberJoinedAt(ctx, t, suConn, tailResp.GetMembership().GetTenant().GetId(), alice.User.ID.String(), nextTS())
		},
		FetchLiveCanonical: fetchLiveCanonical,
		DeleteLeadingRowsForFallback: func(page1IDs []string) {
			if _, err := pubIAM.ScheduleTenantDeletion(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, page1IDs[0]),
				&iamv1.ScheduleTenantDeletionRequest{},
			); err != nil {
				t.Fatalf("fallback ScheduleTenantDeletion(%s): %v", page1IDs[0], err)
			}
		},
	})

	// Security & AAD tamper probes.
	tok := res.FirstNextToken
	_, err := fetchActive(ctx, 2, harness.TamperPageToken(tok))
	harness.AssertInvalidPageToken(t, err)

	// Cross-user replay (Bob presents Alice's token).
	_, err = pubIAM.ListMyTenants(
		customerContext(ctx, bob.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTenantsRequest{Statuses: []string{string(iampub.TenantActive)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Filter drift (PENDING_DELETION filter with ACTIVE-bound token).
	_, err = pubIAM.ListMyTenants(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTenantsRequest{Statuses: []string{string(iampub.TenantPendingDeletion)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Wrong procedure (ListMyTenants token sent to ListInboxItems).
	_, err = notifCli.ListInboxItems(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&notificationsv1.ListInboxItemsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func runOSSListTenantMembersSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	alice, bob bootstrappedTenant,
) {
	t.Helper()
	ctx := t.Context()

	// Provision two dedicated tenants owned by Alice so cross-tenant token replay is tested cleanly.
	tenantAResp, err := pubIAM.CreateTenant(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.CreateTenantRequest{Slug: "member-seam-a", DisplayName: "Member Seam A"},
	)
	tenantAID := harness.Must(t, tenantAResp, err).GetMembership().GetTenant().GetId()

	tenantBResp, err := pubIAM.CreateTenant(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.CreateTenantRequest{Slug: "member-seam-b", DisplayName: "Member Seam B"},
	)
	tenantBID := harness.Must(t, tenantBResp, err).GetMembership().GetTenant().GetId()

	suConn := app.Stack.DB.OpenSuperuser(t)
	nextTS := newMonotonicTestClock(time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC))
	stampMemberJoinedAt(ctx, t, suConn, tenantAID, alice.User.ID.String(), nextTS())

	memberIDs := []string{alice.User.ID.String()}
	for i := 1; i <= 6; i++ {
		uid := addOSSSeamMember(t, app, pubIAM, alice.SessionCookie, tenantAID, fmt.Sprintf("mem-%02d", i))
		stampMemberJoinedAt(ctx, t, suConn, tenantAID, uid, nextTS())
		memberIDs = append(memberIDs, uid)
	}

	removeMidID := memberIDs[3]
	untouched := slices.DeleteFunc(slices.Clone(memberIDs), func(id string) bool { return id == removeMidID })

	fetchMembers := func(callCtx context.Context, pageSize int32, pageToken string) (harness.SeamPage, error) {
		resp, callErr := pubIAM.ListTenantMembers(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, tenantAID),
			&iamv1.ListTenantMembersRequest{PageSize: pageSize, PageToken: pageToken},
		)
		if callErr != nil {
			return harness.SeamPage{}, callErr
		}
		ids := make([]string, 0, len(resp.GetItems()))
		for _, item := range resp.GetItems() {
			ids = append(ids, item.GetUserId())
		}
		return harness.SeamPage{
			IDs:           ids,
			NextPageToken: resp.GetNextPageToken(),
			PrevPageToken: resp.GetPrevPageToken(),
		}, nil
	}

	fetchLiveCanonical := func(callCtx context.Context) []string {
		resp, callErr := pubIAM.ListTenantMembers(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, tenantAID),
			&iamv1.ListTenantMembersRequest{PageSize: 100},
		)
		got := harness.Must(t, resp, callErr)
		ids := make([]string, 0, len(got.GetItems()))
		for _, item := range got.GetItems() {
			ids = append(ids, item.GetUserId())
		}
		return ids
	}

	tailUser := insertTestUser(t, app.Deps.Pool, "mem-tail@example.test", "Member mem-tail")
	tailCookie := harness.IssueCustomerSessionCookie(t, app.Deps.Pool, tailUser.ID, app.Stack.API.IAM.SessionCookieName)

	res := harness.RunPaginationSeam(t, harness.PaginationSeamSpec{
		Name:            "OSS/ListTenantMembers",
		PageSize:        2,
		MidWalkPageSize: 3,
		UntouchedIDs:    untouched,
		Fetch:           fetchMembers,
		OnAfterForwardPage: func(pageNum int, _ harness.SeamPage) {
			if pageNum != 1 {
				return
			}
			if _, remErr := pubIAM.RemoveTenantMember(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, tenantAID),
				&iamv1.RemoveTenantMemberRequest{UserId: removeMidID},
			); remErr != nil {
				t.Fatalf("interleaved RemoveTenantMember(%s): %v", removeMidID, remErr)
			}
			inviteAndAcceptMember(ctx, t, app.Public.URL, pubIAM, alice.SessionCookie, tenantAID, tailUser.Email, tailCookie)
			stampMemberJoinedAt(ctx, t, suConn, tenantAID, tailUser.ID.String(), nextTS())
		},
		FetchLiveCanonical: fetchLiveCanonical,
		DeleteLeadingRowsForFallback: func(page1IDs []string) {
			// page1IDs[0] is the tenant OWNER (cannot be removed); remove page1IDs[1] to leave < PageSize rows ahead of Page 2.
			if _, remErr := pubIAM.RemoveTenantMember(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, tenantAID),
				&iamv1.RemoveTenantMemberRequest{UserId: page1IDs[1]},
			); remErr != nil {
				t.Fatalf("fallback RemoveTenantMember(%s): %v", page1IDs[1], remErr)
			}
		},
	})

	// Security & AAD probes.
	tok := res.FirstNextToken
	_, err = fetchMembers(ctx, 2, harness.TamperPageToken(tok))
	harness.AssertInvalidPageToken(t, err)

	// Cross-tenant replay by same owner on a different tenant.
	_, err = pubIAM.ListTenantMembers(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, tenantBID),
		&iamv1.ListTenantMembersRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Non-member replay MUST fail authorization BEFORE cursor verification (no AAD oracle).
	_, err = pubIAM.ListTenantMembers(
		customerContext(ctx, bob.SessionCookie, app.Public.URL, tenantAID),
		&iamv1.ListTenantMembersRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")

	// Filter drift.
	_, err = pubIAM.ListTenantMembers(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, tenantAID),
		&iamv1.ListTenantMembersRequest{Roles: []string{string(iampub.RoleOwner)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Wrong procedure on same tenant.
	_, err = pubIAM.ListTenantInvitations(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, tenantAID),
		&iamv1.ListTenantInvitationsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func runOSSListInboxItemsSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	notifCli notificationsv1connect.NotificationServiceClient,
	alice, bob bootstrappedTenant,
) {
	t.Helper()
	ctx := t.Context()

	aliceUUID := alice.User.ID.UUID()
	tenantUUID := alice.Tenant.ID.UUID()

	suConn := app.Stack.DB.OpenSuperuser(t)
	nextTS := newMonotonicTestClock(time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC))

	createInbox := func(callCtx context.Context, seq int) string {
		t.Helper()
		created, err := app.Assembly.Notifications.InAppWriter().CreateInboxItem(callCtx, notifpub.CreateInboxItemInput{
			RecipientUserID: aliceUUID,
			ScopeTenantID:   &tenantUUID,
			Category:        notifpub.CategoryOperational,
			Severity:        notifpub.SeverityInfo,
			Locale:          notifpub.LocaleEnUS,
			Title:           fmt.Sprintf("Inbox seam item %02d", seq),
			Body:            fmt.Sprintf("Body %02d", seq),
			ActionPath:      "/inbox",
		})
		if err != nil || created.Item == nil {
			t.Fatalf("CreateInboxItem(%d): res=%+v err=%v", seq, created, err)
		}
		stampInboxCreatedAt(callCtx, t, suConn, created.Item.ID.String(), nextTS())
		return created.Item.ID.String()
	}

	createdAsc := make([]string, 0, 7)
	for i := 1; i <= 7; i++ {
		createdAsc = append(createdAsc, createInbox(ctx, i))
	}
	// ListInboxItems orders by created_at DESC, id DESC.
	baselineDesc := slices.Clone(createdAsc)
	slices.Reverse(baselineDesc)

	deleteMidID := baselineDesc[3]
	untouched := slices.DeleteFunc(slices.Clone(baselineDesc), func(id string) bool { return id == deleteMidID })

	fetchInbox := func(callCtx context.Context, pageSize int32, pageToken string) (harness.SeamPage, error) {
		resp, err := notifCli.ListInboxItems(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&notificationsv1.ListInboxItemsRequest{
				PageSize:  pageSize,
				PageToken: pageToken,
			},
		)
		if err != nil {
			return harness.SeamPage{}, err
		}
		ids := make([]string, 0, len(resp.GetItems()))
		for _, item := range resp.GetItems() {
			ids = append(ids, item.GetId())
		}
		return harness.SeamPage{
			IDs:           ids,
			NextPageToken: resp.GetNextPageToken(),
			PrevPageToken: resp.GetPrevPageToken(),
		}, nil
	}

	fetchLiveCanonical := func(callCtx context.Context) []string {
		resp, err := notifCli.ListInboxItems(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&notificationsv1.ListInboxItemsRequest{PageSize: 100},
		)
		got := harness.Must(t, resp, err)
		ids := make([]string, 0, len(got.GetItems()))
		for _, item := range got.GetItems() {
			ids = append(ids, item.GetId())
		}
		return ids
	}

	res := harness.RunPaginationSeam(t, harness.PaginationSeamSpec{
		Name:            "OSS/ListInboxItems",
		PageSize:        2,
		MidWalkPageSize: 3,
		UntouchedIDs:    untouched,
		Fetch:           fetchInbox,
		OnAfterForwardPage: func(pageNum int, _ harness.SeamPage) {
			if pageNum != 1 {
				return
			}
			// Interleave: delete an upcoming older item AND insert a brand-new item at the DESC head.
			if _, err := notifCli.DeleteInboxItem(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
				&notificationsv1.DeleteInboxItemRequest{ItemId: deleteMidID},
			); err != nil {
				t.Fatalf("interleaved DeleteInboxItem(%s): %v", deleteMidID, err)
			}
			_ = createInbox(ctx, 99)
		},
		FetchLiveCanonical: fetchLiveCanonical,
		DeleteLeadingRowsForFallback: func(page1IDs []string) {
			if _, err := notifCli.DeleteInboxItem(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
				&notificationsv1.DeleteInboxItemRequest{ItemId: page1IDs[0]},
			); err != nil {
				t.Fatalf("fallback DeleteInboxItem(%s): %v", page1IDs[0], err)
			}
		},
	})

	// Security & AAD probes.
	tok := res.FirstNextToken
	_, err := fetchInbox(ctx, 2, harness.TamperPageToken(tok))
	harness.AssertInvalidPageToken(t, err)

	// Cross-user replay.
	_, err = notifCli.ListInboxItems(
		customerContext(ctx, bob.SessionCookie, app.Public.URL, ""),
		&notificationsv1.ListInboxItemsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Filter drift (read_state changed).
	_, err = notifCli.ListInboxItems(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&notificationsv1.ListInboxItemsRequest{
			ReadState: notificationsv1.ReadStateFilter_READ_STATE_FILTER_UNREAD,
			PageSize:  2,
			PageToken: tok,
		},
	)
	harness.AssertInvalidPageToken(t, err)

	// Wrong procedure (ListInboxItems token sent to ListMyTenants).
	_, err = pubIAM.ListMyTenants(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTenantsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func addOSSSeamMember(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	ownerCookie, tenantID, slug string,
) string {
	t.Helper()
	email := slug + "@example.test"
	u := insertTestUser(t, app.Deps.Pool, email, "Member "+slug)
	cookie := harness.IssueCustomerSessionCookie(t, app.Deps.Pool, u.ID, app.Stack.API.IAM.SessionCookieName)
	inviteAndAcceptMember(t.Context(), t, app.Public.URL, pubIAM, ownerCookie, tenantID, email, cookie)
	return u.ID.String()
}

func inviteAndAcceptMember(
	ctx context.Context,
	t *testing.T,
	pubURL string,
	pubIAM harness.PublicClients,
	ownerCookie, tenantID, email, memberCookie string,
) {
	t.Helper()
	invResp, invErr := pubIAM.CreateTenantInvitation(
		customerContext(ctx, ownerCookie, pubURL, tenantID),
		&iamv1.CreateTenantInvitationRequest{Email: email, Role: string(iampub.RoleMember)},
	)
	manualPath := harness.Must(t, invResp, invErr).GetManualInvitePath()
	_, inviteTok, found := strings.Cut(manualPath, "/teams/invites/")
	if !found || inviteTok == "" {
		t.Fatalf("unexpected manual_invite_path %q", manualPath)
	}
	if _, accErr := pubIAM.AcceptTenantInvitation(
		customerContext(ctx, memberCookie, pubURL, ""),
		&iamv1.AcceptTenantInvitationRequest{Token: inviteTok},
	); accErr != nil {
		t.Fatalf("AcceptTenantInvitation(%s): %v", email, accErr)
	}
}

func newMonotonicTestClock(base time.Time) func() time.Time {
	cur := base
	return func() time.Time {
		cur = cur.Add(time.Second)
		return cur
	}
}

func stampMemberJoinedAt(ctx context.Context, t *testing.T, conn *pgx.Conn, tenantID, userID string, joinedAt time.Time) {
	t.Helper()
	tid, err := iampub.ParseTenantID(tenantID)
	if err != nil {
		t.Fatalf("parse tenant id %q: %v", tenantID, err)
	}
	uid, err := iampub.ParseUserID(userID)
	if err != nil {
		t.Fatalf("parse user id %q: %v", userID, err)
	}
	tag, err := conn.Exec(
		ctx,
		`UPDATE public.iam_tenant_members SET joined_at = $1 WHERE tenant_id = $2 AND user_id = $3`,
		joinedAt, tid.UUID(), uid.UUID(),
	)
	if err != nil {
		t.Fatalf("stampMemberJoinedAt(%s, %s): %v", tenantID, userID, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("stampMemberJoinedAt(%s, %s): updated %d rows, want 1", tenantID, userID, tag.RowsAffected())
	}
}

func stampInboxCreatedAt(ctx context.Context, t *testing.T, conn *pgx.Conn, itemID string, createdAt time.Time) {
	t.Helper()
	iid, err := notifpub.ParseInboxItemID(itemID)
	if err != nil {
		t.Fatalf("parse inbox item id %q: %v", itemID, err)
	}
	tag, err := conn.Exec(
		ctx,
		`UPDATE public.notif_inbox_items SET created_at = $1 WHERE id = $2`,
		createdAt, iid.UUID(),
	)
	if err != nil {
		t.Fatalf("stampInboxCreatedAt(%s): %v", itemID, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("stampInboxCreatedAt(%s): updated %d rows, want 1", itemID, tag.RowsAffected())
	}
}

func markSessionStepUpVerified(t *testing.T, appPool *db.Pool, userID iampub.UserID) {
	t.Helper()
	if _, err := appPool.RawPool().Exec(
		t.Context(),
		`UPDATE iam_sessions SET step_up_verified_at = $1 WHERE user_id = $2`,
		time.Now().UTC().Truncate(time.Microsecond), userID.UUID(),
	); err != nil {
		t.Fatalf("markSessionStepUpVerified(%s): %v", userID, err)
	}
}
