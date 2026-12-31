package site

import (
	"context"
	"fmt"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type versionResult struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// NewSiteCommand builds the site command group.
func NewSiteCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (sitev1connect.SiteServiceClient, error) {
		rpc, err := rt.PublicRPC(ctx, inv)
		if err != nil {
			return nil, err
		}
		return sitev1connect.NewSiteServiceClient(rpc.Conn()), nil
	}
	cmd := &clikit.Command{
		Name:  "site",
		Short: "Inspect server metadata and capabilities",
	}
	cmd.Add(
		clikit.Unary("meta", "Fetch site metadata", client, sitev1connect.SiteServiceClient.GetSiteMeta,
			clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true}),
		),
	)
	return cmd
}

// NewVersionCommand builds the version command.
func NewVersionCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "version",
		Short:       "Print CLI version information",
		LocalOnly:   true,
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			res := versionResult{
				Name:    runtime.AppName,
				Version: rt.Version(),
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Message(fmt.Sprintf("%s %s", res.Name, res.Version)),
			})
		},
	}
}
