package memohcli

import (
	"context"
	"fmt"
	"strings"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/kernel/clikit"
)

func (rt *Runtime) teamClient(ctx context.Context, inv *clikit.Invocation) (iamv1connect.TeamServiceClient, error) {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return nil, err
	}
	return iamv1connect.NewTeamServiceClient(rpc.Conn()), nil
}

func (rt *Runtime) credClient(ctx context.Context, inv *clikit.Invocation) (iamv1connect.CredentialServiceClient, error) {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return nil, err
	}
	return iamv1connect.NewCredentialServiceClient(rpc.Conn()), nil
}

func (rt *Runtime) notifClient(ctx context.Context, inv *clikit.Invocation) (notificationsv1connect.NotificationServiceClient, error) {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return nil, err
	}
	return notificationsv1connect.NewNotificationServiceClient(rpc.Conn()), nil
}

func (rt *Runtime) siteClient(ctx context.Context, inv *clikit.Invocation) (sitev1connect.SiteServiceClient, error) {
	rpc, err := rt.PublicRPC(ctx, inv)
	if err != nil {
		return nil, err
	}
	return sitev1connect.NewSiteServiceClient(rpc.Conn()), nil
}

func (rt *Runtime) teamCommand() *clikit.Command {
	invite := &clikit.Command{
		Name:  "invite",
		Short: "Manage team invitations",
	}
	invite.Add(
		clikit.Unary("create", "Invite a user to the active team", rt.teamClient, iamv1connect.TeamServiceClient.CreateTeamInvitation, clikit.OptionalArgs("email"), clikit.Require("email")),
		clikit.Unary("list", "List invitations for the active team", rt.teamClient, iamv1connect.TeamServiceClient.ListTeamInvitations),
		clikit.Unary("resend", "Resend a pending team invitation", rt.teamClient, iamv1connect.TeamServiceClient.ResendTeamInvitation, clikit.Args("invitation_id")),
		clikit.Unary("revoke", "Revoke a pending team invitation", rt.teamClient, iamv1connect.TeamServiceClient.RevokeTeamInvitation, clikit.Args("invitation_id")),
		clikit.Unary("accept", "Accept a team invitation token", rt.teamClient, iamv1connect.TeamServiceClient.AcceptTeamInvitation, clikit.Args("token")),
	)

	cmd := &clikit.Command{
		Name:  "team",
		Short: "Inspect, create, and switch teams",
	}
	cmd.Add(
		clikit.Unary("list", "List teams you belong to", rt.teamClient, iamv1connect.TeamServiceClient.ListMyTeams),
		clikit.Unary("get", "Show the active team", rt.teamClient, iamv1connect.TeamServiceClient.GetCurrentTeam, clikit.Aliases("current")),
		rt.teamSwitchCommand(),
		clikit.Unary("create", "Create a new team", rt.teamClient, iamv1connect.TeamServiceClient.CreateTeam, clikit.OptionalArgs("slug", "display_name"), clikit.Require("slug", "display_name")),
		clikit.Unary("members", "List members of the active team", rt.teamClient, iamv1connect.TeamServiceClient.ListTeamMembers),
		invite,
	)
	return cmd
}

func (rt *Runtime) teamSwitchCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "switch",
		Short: "Select the active team by ID or slug",
		Usage: "<team_id|slug>",
		Args:  clikit.ExactArgs(1),
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			target := strings.TrimSpace(inv.Args[0])
			tc, err := rt.teamClient(ctx, inv)
			if err != nil {
				return err
			}
			matched, err := findMyTeam(ctx, tc, target)
			if err != nil {
				return err
			}
			store, err := rt.Store(inv)
			if err != nil {
				return err
			}
			profileName := ""
			if err := store.Update(func(c *clikit.Config) error {
				profileName = c.ResolveName(rt.ProfileName(inv))
				c.Profile(profileName).Team = matched.GetId()
				return nil
			}); err != nil {
				return err
			}
			return inv.Print(clikit.Fields{
				{Key: fieldProfile, Value: profileName},
				{Key: "team_id", Value: matched.GetId()},
				{Key: "slug", Value: matched.GetSlug()},
				{Key: "display_name", Value: matched.GetDisplayName()},
			})
		},
	}
}

func findMyTeam(ctx context.Context, tc iamv1connect.TeamServiceClient, target string) (*iamv1.Team, error) {
	const teamSwitchPageSize int32 = 100
	pageToken := ""
	for {
		res, err := tc.ListMyTeams(ctx, &iamv1.ListMyTeamsRequest{
			PageSize:  teamSwitchPageSize,
			PageToken: pageToken,
		})
		if err != nil {
			return nil, err
		}
		for _, m := range res.GetItems() {
			t := m.GetTeam()
			if t != nil && (t.GetId() == target || t.GetSlug() == target) {
				return t, nil
			}
		}
		next := res.GetNextPageToken()
		if next == "" || next == pageToken {
			return nil, clikit.Usagef("team %q not found in your memberships", target)
		}
		pageToken = next
	}
}

func (rt *Runtime) tokenCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "token",
		Short: "Manage personal access tokens",
	}
	cmd.Add(
		clikit.Unary("list", "List personal access tokens", rt.credClient, iamv1connect.CredentialServiceClient.ListPersonalAccessTokens),
		clikit.Unary("create", "Create a personal access token", rt.credClient, iamv1connect.CredentialServiceClient.CreatePersonalAccessToken, clikit.OptionalArgs("name"), clikit.Require("name")),
		clikit.Unary("rotate", "Rotate a personal access token", rt.credClient, iamv1connect.CredentialServiceClient.RotatePersonalAccessToken, clikit.Args("token_id")),
		clikit.Unary("revoke", "Revoke a personal access token", rt.credClient, iamv1connect.CredentialServiceClient.RevokePersonalAccessToken, clikit.Args("token_id")),
	)
	return cmd
}

func (rt *Runtime) teamKeyCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "team-key",
		Short: "Manage team API keys",
	}
	cmd.Add(
		clikit.Unary("list", "List team API keys", rt.credClient, iamv1connect.CredentialServiceClient.ListTeamAPIKeys),
		clikit.Unary("create", "Create a team API key", rt.credClient, iamv1connect.CredentialServiceClient.CreateTeamAPIKey, clikit.OptionalArgs("name"), clikit.Require("name")),
		clikit.Unary("rotate", "Rotate a team API key", rt.credClient, iamv1connect.CredentialServiceClient.RotateTeamAPIKey, clikit.Args("key_id")),
		clikit.Unary("revoke", "Revoke a team API key", rt.credClient, iamv1connect.CredentialServiceClient.RevokeTeamAPIKey, clikit.Args("key_id")),
	)
	return cmd
}

func (rt *Runtime) inboxCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "inbox",
		Short: "Read notifications and manage preferences",
	}
	cmd.Add(
		clikit.Unary("list", "List inbox items", rt.notifClient, notificationsv1connect.NotificationServiceClient.ListInboxItems),
		clikit.Unary("unread", "Show unread notification count", rt.notifClient, notificationsv1connect.NotificationServiceClient.GetUnreadCount, clikit.Aliases("unread-count")),
		clikit.Unary("read", "Mark an inbox item as read", rt.notifClient, notificationsv1connect.NotificationServiceClient.MarkInboxItemRead, clikit.Args("item_id")),
		clikit.Unary("read-all", "Mark all inbox items as read", rt.notifClient, notificationsv1connect.NotificationServiceClient.MarkAllInboxRead),
		clikit.Unary("delete", "Delete an inbox item", rt.notifClient, notificationsv1connect.NotificationServiceClient.DeleteInboxItem, clikit.Args("item_id")),
		clikit.Unary("prefs", "Show notification preferences", rt.notifClient, notificationsv1connect.NotificationServiceClient.GetPreferences, clikit.Render(func(inv *clikit.Invocation, res *notifv1.GetPreferencesResponse) error {
			return inv.Print(res)
		})),
	)
	return cmd
}

func (rt *Runtime) siteCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "site",
		Short: "Inspect server metadata and capabilities",
	}
	cmd.Add(
		clikit.Unary("meta", "Fetch site metadata", rt.siteClient, sitev1connect.SiteServiceClient.GetSiteMeta),
	)
	return cmd
}

func (rt *Runtime) versionCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "version",
		Short: "Print CLI version information",
		Args:  clikit.NoArgs,
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			if inv.JSON() {
				return inv.Print(map[string]string{"name": AppName, "version": rt.version})
			}
			return inv.Print(clikit.Message(fmt.Sprintf("%s %s", AppName, rt.version)))
		},
	}
}
