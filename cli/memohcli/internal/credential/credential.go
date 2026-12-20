package credential

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type credClientFn = func(context.Context, *clikit.Invocation) (iamv1connect.CredentialServiceClient, error)

// NewTokenCommand builds the personal access token command group.
func NewTokenCommand(rt *runtime.Runtime) *clikit.Command {
	client := credClient(rt)
	return newGroup("token", "Manage personal access tokens",
		listCmd("List personal access tokens", client, iamv1connect.CredentialServiceClient.ListPersonalAccessTokens),
		createCmd("Create a personal access token", client, iamv1connect.CredentialServiceClient.CreatePersonalAccessToken),
		rotateCmd("Rotate a personal access token", "token_id", client, iamv1connect.CredentialServiceClient.RotatePersonalAccessToken),
		revokeCmd("Revoke a personal access token", "token_id", client, iamv1connect.CredentialServiceClient.RevokePersonalAccessToken),
		scopesCmd("List grantable scopes for personal access tokens", "CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN", false, client),
	)
}

// NewTeamKeyCommand builds the team API key command group.
func NewTeamKeyCommand(rt *runtime.Runtime) *clikit.Command {
	client := credClient(rt)
	return newGroup("team-key", "Manage team API keys",
		listCmd("List team API keys", client, iamv1connect.CredentialServiceClient.ListTenantAPIKeys),
		createCmd("Create a team API key", client, iamv1connect.CredentialServiceClient.CreateTenantAPIKey),
		rotateCmd("Rotate a team API key", "key_id", client, iamv1connect.CredentialServiceClient.RotateTenantAPIKey),
		revokeCmd("Revoke a team API key", "key_id", client, iamv1connect.CredentialServiceClient.RevokeTenantAPIKey),
		scopesCmd("List grantable scopes for team API keys", "CREDENTIAL_KIND_TENANT_API_KEY", true, client),
	)
}

func scopesCmd(short, kind string, hideScopedTeam bool, client credClientFn) *clikit.Command {
	opts := []clikit.UnaryOption{
		clikit.Default("kind", kind),
		clikit.Hide("kind"),
		clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true}),
	}
	if hideScopedTeam {
		opts = append(opts, clikit.Hide("scoped_tenant_id"))
	}
	return clikit.Unary("scopes", short, client, iamv1connect.CredentialServiceClient.GetGrantableScopes, opts...)
}

func newGroup(name, short string, subs ...*clikit.Command) *clikit.Command {
	cmd := &clikit.Command{Name: name, Short: short}
	cmd.Add(subs...)
	return cmd
}

func listCmd[R any, Req interface {
	*R
	proto.Message
}, Res proto.Message](
	short string,
	client credClientFn,
	method func(iamv1connect.CredentialServiceClient, context.Context, Req) (Res, error),
) *clikit.Command {
	return clikit.Unary("list", short, client, method,
		clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true}),
	)
}

func createCmd[R any, Req interface {
	*R
	proto.Message
}, Res proto.Message](
	short string,
	client credClientFn,
	method func(iamv1connect.CredentialServiceClient, context.Context, Req) (Res, error),
) *clikit.Command {
	return clikit.Unary("create", short, client, method,
		clikit.OptionalArgs("name"), clikit.Require("name"),
		clikit.Annotate(clikit.Annotations{RequiresAuth: true}),
	)
}

func rotateCmd[R any, Req interface {
	*R
	proto.Message
}, Res proto.Message](
	short, idField string,
	client credClientFn,
	method func(iamv1connect.CredentialServiceClient, context.Context, Req) (Res, error),
) *clikit.Command {
	return clikit.Unary("rotate", short, client, method,
		clikit.Args(idField),
		clikit.Annotate(clikit.Annotations{Destructive: true, RequiresAuth: true}),
	)
}

func revokeCmd[R any, Req interface {
	*R
	proto.Message
}, Res proto.Message](
	short, idField string,
	client credClientFn,
	method func(iamv1connect.CredentialServiceClient, context.Context, Req) (Res, error),
) *clikit.Command {
	return clikit.Unary("revoke", short, client, method,
		clikit.Args(idField),
		clikit.Annotate(clikit.Annotations{Destructive: true, Idempotent: true, RequiresAuth: true}),
	)
}

func credClient(rt *runtime.Runtime) credClientFn {
	return func(ctx context.Context, inv *clikit.Invocation) (iamv1connect.CredentialServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return iamv1connect.NewCredentialServiceClient(rpc.Conn()), nil
	}
}
