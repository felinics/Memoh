package team

import (
	"context"
	"strings"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const teamSwitchPageSize int32 = 100

type switchResult struct {
	Profile     string `json:"profile"`
	TeamID      string `json:"team_id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

type teamClientFn = func(context.Context, *clikit.Invocation) (iamv1connect.TeamServiceClient, error)

// NewCommand builds the team command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (iamv1connect.TeamServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return iamv1connect.NewTeamServiceClient(rpc.Conn()), nil
	}

	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})

	cmd := &clikit.Command{
		Name:  "team",
		Short: "Inspect, create, and switch teams",
	}
	cmd.Add(
		clikit.Unary("list", "List teams you belong to", client, iamv1connect.TeamServiceClient.ListMyTeams, readOnlyAuth),
		clikit.Unary("get", "Show the active team", client, iamv1connect.TeamServiceClient.GetCurrentTeam, clikit.Aliases("current"), readOnlyAuth),
		switchCommand(rt, client),
		clikit.Unary("create", "Create a new team", client, iamv1connect.TeamServiceClient.CreateTeam,
			clikit.OptionalArgs("display_name", "slug"), clikit.Require("display_name"),
			clikit.Annotate(clikit.Annotations{RequiresAuth: true}),
		),
		clikit.Unary("update", "Update active team settings", client, iamv1connect.TeamServiceClient.UpdateTeam,
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("members", "List members of the active team", client, iamv1connect.TeamServiceClient.ListTeamMembers, readOnlyAuth),
		clikit.Unary("member-role", "Update a team member's role", client, iamv1connect.TeamServiceClient.UpdateTeamMemberRole,
			clikit.Aliases("set-member-role"),
			clikit.Args("user_id"), clikit.OptionalArgs("role"), clikit.Require("role"),
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("member-remove", "Remove a member from the active team", client, iamv1connect.TeamServiceClient.RemoveTeamMember,
			clikit.Aliases("remove-member"),
			clikit.Args("user_id"),
			clikit.Annotate(clikit.Annotations{Destructive: true, Idempotent: true, RequiresAuth: true}),
		),
		inviteCommand(client, readOnlyAuth),
	)
	return cmd
}

func inviteCommand(client teamClientFn, readOnlyAuth clikit.UnaryOption) *clikit.Command {
	invite := &clikit.Command{
		Name:  "invite",
		Short: "Manage team invitations",
	}
	invite.Add(
		clikit.Unary("create", "Invite a user to the active team", client, iamv1connect.TeamServiceClient.CreateTeamInvitation,
			clikit.OptionalArgs("email"), clikit.Require("email"),
			clikit.Annotate(clikit.Annotations{RequiresAuth: true}),
		),
		clikit.Unary("list", "List invitations for the active team", client, iamv1connect.TeamServiceClient.ListTeamInvitations, readOnlyAuth),
		clikit.Unary("resend", "Resend a pending team invitation", client, iamv1connect.TeamServiceClient.ResendTeamInvitation,
			clikit.Args("invitation_id"),
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("revoke", "Revoke a pending team invitation", client, iamv1connect.TeamServiceClient.RevokeTeamInvitation,
			clikit.Args("invitation_id"),
			clikit.Annotate(clikit.Annotations{Destructive: true, Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("accept", "Accept a team invitation token", client, iamv1connect.TeamServiceClient.AcceptTeamInvitation,
			clikit.Args("token"), clikit.Hide("token"),
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
	)
	return invite
}

func switchCommand(
	rt *runtime.Runtime,
	client teamClientFn,
) *clikit.Command {
	return &clikit.Command{
		Name:  "switch",
		Short: "Select the active team by ID or slug",
		Usage: "<team_id|slug>",
		Args: []clikit.ArgSpec{
			{Name: "team", Description: "Team ID or slug", Required: true},
		},
		Annotations: clikit.Annotations{Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			target := strings.TrimSpace(inv.Args[0])
			tc, err := client(ctx, inv)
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
			res := switchResult{
				Profile:     profileName,
				TeamID:      matched.GetId(),
				Slug:        matched.GetSlug(),
				DisplayName: matched.GetDisplayName(),
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: "profile", Value: res.Profile},
					{Key: "team_id", Value: res.TeamID},
					{Key: "slug", Value: res.Slug},
					{Key: "display_name", Value: res.DisplayName},
				},
			})
		},
	}
}

func findMyTeam(ctx context.Context, tc iamv1connect.TeamServiceClient, target string) (*iamv1.Team, error) {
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
