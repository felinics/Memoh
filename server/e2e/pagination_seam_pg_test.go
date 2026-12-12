package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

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
			cfg.IAM.MaxTeamsPerUser = 0
		}),
	)

	pubIAM := harness.NewPublicClients(app.Public.Client(), app.Public.URL)
	notifCli := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(app.Public.Client(), app.Public.URL))

	alice := provisionTeamViaConnectRPC(
		t, app.Deps.Pool, app.Public.URL, pubIAM,
		"alice-page@example.test", "Alice Page", "alice-base", "Alice Base",
	)
	markSessionStepUpVerified(t, app.Deps.Pool, alice.User.ID)
	bob := provisionTeamViaConnectRPC(
		t, app.Deps.Pool, app.Public.URL, pubIAM,
		"bob-page@example.test", "Bob Page", "bob-base", "Bob Base",
	)

	t.Run("ListMyTeams", func(t *testing.T) {
		runOSSListMyTeamsSeam(t, app, pubIAM, notifCli, alice, bob)
	})
	t.Run("ListTeamMembers", func(t *testing.T) {
		runOSSListTeamMembersSeam(t, app, pubIAM, alice, bob)
	})
	t.Run("ListInboxItems", func(t *testing.T) {
		runOSSListInboxItemsSeam(t, app, pubIAM, notifCli, alice, bob)
	})
}

func runOSSListMyTeamsSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	notifCli notificationsv1connect.NotificationServiceClient,
	alice, bob bootstrappedTeam,
) {
	t.Helper()
	ctx := t.Context()

	teamIDs := []string{alice.Team.ID.String()}
	for i := 1; i <= 6; i++ {
		time.Sleep(2 * time.Millisecond)
		resp, err := pubIAM.CreateTeam(
			customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.CreateTeamRequest{
				Slug:        fmt.Sprintf("alice-seam-%02d", i),
				DisplayName: fmt.Sprintf("Alice Seam %02d", i),
			},
		)
		created := harness.Must(t, resp, err)
		teamIDs = append(teamIDs, created.GetMembership().GetTeam().GetId())
	}

	deleteMidID := teamIDs[3]
	untouched := slices.DeleteFunc(slices.Clone(teamIDs), func(id string) bool { return id == deleteMidID })

	fetchActive := func(callCtx context.Context, pageSize int32, pageToken string) (harness.SeamPage, error) {
		resp, err := pubIAM.ListMyTeams(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.ListMyTeamsRequest{
				Statuses:  []string{string(iampub.TeamActive)},
				PageSize:  pageSize,
				PageToken: pageToken,
			},
		)
		if err != nil {
			return harness.SeamPage{}, err
		}
		ids := make([]string, 0, len(resp.GetItems()))
		for _, item := range resp.GetItems() {
			ids = append(ids, item.GetTeam().GetId())
		}
		return harness.SeamPage{
			IDs:           ids,
			NextPageToken: resp.GetNextPageToken(),
			PrevPageToken: resp.GetPrevPageToken(),
		}, nil
	}

	fetchLiveCanonical := func(callCtx context.Context) []string {
		resp, err := pubIAM.ListMyTeams(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, ""),
			&iamv1.ListMyTeamsRequest{
				Statuses: []string{string(iampub.TeamActive)},
				PageSize: 100,
			},
		)
		got := harness.Must(t, resp, err)
		ids := make([]string, 0, len(got.GetItems()))
		for _, item := range got.GetItems() {
			ids = append(ids, item.GetTeam().GetId())
		}
		return ids
	}

	res := harness.RunPaginationSeam(t, harness.PaginationSeamSpec{
		Name:            "OSS/ListMyTeams",
		PageSize:        2,
		MidWalkPageSize: 3,
		UntouchedIDs:    untouched,
		Fetch:           fetchActive,
		OnAfterForwardPage: func(pageNum int, _ harness.SeamPage) {
			if pageNum != 1 {
				return
			}
			// Real runtime-role mutations interleaved between Page 1 and Page 2:
			// 1. Transition a middle ACTIVE team to PENDING_DELETION so it drops from the ACTIVE view.
			if _, err := pubIAM.ScheduleTeamDeletion(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, deleteMidID),
				&iamv1.ScheduleTeamDeletionRequest{},
			); err != nil {
				t.Fatalf("interleaved ScheduleTeamDeletion(%s): %v", deleteMidID, err)
			}
			// 2. Insert a brand-new ACTIVE team at the tail.
			time.Sleep(2 * time.Millisecond)
			if _, err := pubIAM.CreateTeam(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
				&iamv1.CreateTeamRequest{Slug: "alice-seam-tail", DisplayName: "Alice Seam Tail"},
			); err != nil {
				t.Fatalf("interleaved CreateTeam: %v", err)
			}
		},
		FetchLiveCanonical: fetchLiveCanonical,
		DeleteLeadingRowsForFallback: func(page1IDs []string) {
			if _, err := pubIAM.ScheduleTeamDeletion(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, page1IDs[0]),
				&iamv1.ScheduleTeamDeletionRequest{},
			); err != nil {
				t.Fatalf("fallback ScheduleTeamDeletion(%s): %v", page1IDs[0], err)
			}
		},
	})

	// Security & AAD tamper probes.
	tok := res.FirstNextToken
	_, err := fetchActive(ctx, 2, harness.TamperPageToken(tok))
	harness.AssertInvalidPageToken(t, err)

	// Cross-user replay (Bob presents Alice's token).
	_, err = pubIAM.ListMyTeams(
		customerContext(ctx, bob.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTeamsRequest{Statuses: []string{string(iampub.TeamActive)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Filter drift (PENDING_DELETION filter with ACTIVE-bound token).
	_, err = pubIAM.ListMyTeams(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTeamsRequest{Statuses: []string{string(iampub.TeamPendingDeletion)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Wrong procedure (ListMyTeams token sent to ListInboxItems).
	_, err = notifCli.ListInboxItems(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&notificationsv1.ListInboxItemsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func runOSSListTeamMembersSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	alice, bob bootstrappedTeam,
) {
	t.Helper()
	ctx := t.Context()

	// Provision two dedicated teams owned by Alice so cross-team token replay is tested cleanly.
	teamAResp, err := pubIAM.CreateTeam(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.CreateTeamRequest{Slug: "member-seam-a", DisplayName: "Member Seam A"},
	)
	teamAID := harness.Must(t, teamAResp, err).GetMembership().GetTeam().GetId()

	teamBResp, err := pubIAM.CreateTeam(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.CreateTeamRequest{Slug: "member-seam-b", DisplayName: "Member Seam B"},
	)
	teamBID := harness.Must(t, teamBResp, err).GetMembership().GetTeam().GetId()

	memberIDs := []string{alice.User.ID.String()}
	for i := 1; i <= 6; i++ {
		memberIDs = append(memberIDs, addOSSSeamMember(t, app, pubIAM, alice.SessionCookie, teamAID, fmt.Sprintf("mem-%02d", i)))
	}

	removeMidID := memberIDs[3]
	untouched := slices.DeleteFunc(slices.Clone(memberIDs), func(id string) bool { return id == removeMidID })

	fetchMembers := func(callCtx context.Context, pageSize int32, pageToken string) (harness.SeamPage, error) {
		resp, callErr := pubIAM.ListTeamMembers(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, teamAID),
			&iamv1.ListTeamMembersRequest{PageSize: pageSize, PageToken: pageToken},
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
		resp, callErr := pubIAM.ListTeamMembers(
			customerContext(callCtx, alice.SessionCookie, app.Public.URL, teamAID),
			&iamv1.ListTeamMembersRequest{PageSize: 100},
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
		Name:            "OSS/ListTeamMembers",
		PageSize:        2,
		MidWalkPageSize: 3,
		UntouchedIDs:    untouched,
		Fetch:           fetchMembers,
		OnAfterForwardPage: func(pageNum int, _ harness.SeamPage) {
			if pageNum != 1 {
				return
			}
			if _, remErr := pubIAM.RemoveTeamMember(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, teamAID),
				&iamv1.RemoveTeamMemberRequest{UserId: removeMidID},
			); remErr != nil {
				t.Fatalf("interleaved RemoveTeamMember(%s): %v", removeMidID, remErr)
			}
			inviteAndAcceptMember(ctx, t, app.Public.URL, pubIAM, alice.SessionCookie, teamAID, tailUser.Email, tailCookie)
		},
		FetchLiveCanonical: fetchLiveCanonical,
		DeleteLeadingRowsForFallback: func(page1IDs []string) {
			// page1IDs[0] is the team OWNER (cannot be removed); remove page1IDs[1] to leave < PageSize rows ahead of Page 2.
			if _, remErr := pubIAM.RemoveTeamMember(
				customerContext(ctx, alice.SessionCookie, app.Public.URL, teamAID),
				&iamv1.RemoveTeamMemberRequest{UserId: page1IDs[1]},
			); remErr != nil {
				t.Fatalf("fallback RemoveTeamMember(%s): %v", page1IDs[1], remErr)
			}
		},
	})

	// Security & AAD probes.
	tok := res.FirstNextToken
	_, err = fetchMembers(ctx, 2, harness.TamperPageToken(tok))
	harness.AssertInvalidPageToken(t, err)

	// Cross-team replay by same owner on a different team.
	_, err = pubIAM.ListTeamMembers(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, teamBID),
		&iamv1.ListTeamMembersRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Non-member replay MUST fail authorization BEFORE cursor verification (no AAD oracle).
	_, err = pubIAM.ListTeamMembers(
		customerContext(ctx, bob.SessionCookie, app.Public.URL, teamAID),
		&iamv1.ListTeamMembersRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")

	// Filter drift.
	_, err = pubIAM.ListTeamMembers(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, teamAID),
		&iamv1.ListTeamMembersRequest{Roles: []string{string(iampub.RoleOwner)}, PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)

	// Wrong procedure on same team.
	_, err = pubIAM.ListTeamInvitations(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, teamAID),
		&iamv1.ListTeamInvitationsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func runOSSListInboxItemsSeam(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	notifCli notificationsv1connect.NotificationServiceClient,
	alice, bob bootstrappedTeam,
) {
	t.Helper()
	ctx := t.Context()

	aliceUUID := alice.User.ID.UUID()
	teamUUID := alice.Team.ID.UUID()

	createInbox := func(callCtx context.Context, seq int) string {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		created, err := app.Assembly.Notifications.InAppWriter().CreateInboxItem(callCtx, notifpub.CreateInboxItemInput{
			RecipientUserID: aliceUUID,
			ScopeTeamID:     &teamUUID,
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

	// Wrong procedure (ListInboxItems token sent to ListMyTeams).
	_, err = pubIAM.ListMyTeams(
		customerContext(ctx, alice.SessionCookie, app.Public.URL, ""),
		&iamv1.ListMyTeamsRequest{PageSize: 2, PageToken: tok},
	)
	harness.AssertInvalidPageToken(t, err)
}

func addOSSSeamMember(
	t *testing.T,
	app *harness.OSSApp,
	pubIAM harness.PublicClients,
	ownerCookie, teamID, slug string,
) string {
	t.Helper()
	email := slug + "@example.test"
	u := insertTestUser(t, app.Deps.Pool, email, "Member "+slug)
	cookie := harness.IssueCustomerSessionCookie(t, app.Deps.Pool, u.ID, app.Stack.API.IAM.SessionCookieName)
	inviteAndAcceptMember(t.Context(), t, app.Public.URL, pubIAM, ownerCookie, teamID, email, cookie)
	return u.ID.String()
}

func inviteAndAcceptMember(
	ctx context.Context,
	t *testing.T,
	pubURL string,
	pubIAM harness.PublicClients,
	ownerCookie, teamID, email, memberCookie string,
) {
	t.Helper()
	invResp, invErr := pubIAM.CreateTeamInvitation(
		customerContext(ctx, ownerCookie, pubURL, teamID),
		&iamv1.CreateTeamInvitationRequest{Email: email, Role: string(iampub.RoleMember)},
	)
	manualPath := harness.Must(t, invResp, invErr).GetManualInvitePath()
	_, inviteTok, found := strings.Cut(manualPath, "/teams/invites/")
	if !found || inviteTok == "" {
		t.Fatalf("unexpected manual_invite_path %q", manualPath)
	}
	time.Sleep(2 * time.Millisecond)
	if _, accErr := pubIAM.AcceptTeamInvitation(
		customerContext(ctx, memberCookie, pubURL, ""),
		&iamv1.AcceptTeamInvitationRequest{Token: inviteTok},
	); accErr != nil {
		t.Fatalf("AcceptTeamInvitation(%s): %v", email, accErr)
	}
}

func markSessionStepUpVerified(t *testing.T, appPool *db.Pool, userID iampub.UserID) {
	t.Helper()
	if _, err := appPool.RawPool().Exec(
		t.Context(),
		`UPDATE iam_sessions SET step_up_verified_at = now() WHERE user_id = $1`,
		userID.UUID(),
	); err != nil {
		t.Fatalf("markSessionStepUpVerified(%s): %v", userID, err)
	}
}
