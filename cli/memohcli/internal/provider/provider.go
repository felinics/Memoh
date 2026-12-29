package provider

import (
	"context"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// NewCommand builds the Kodex-aligned provider command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (llmrequestsv1connect.LlmProviderServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return llmrequestsv1connect.NewLlmProviderServiceClient(rpc.Conn()), nil
	}
	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})
	writeAuth := clikit.Annotate(clikit.Annotations{RequiresAuth: true})
	destructiveAuth := clikit.Annotate(clikit.Annotations{Destructive: true, RequiresAuth: true})

	modelsCmd := &clikit.Command{
		Name:  "models",
		Short: "Inspect and refresh provider model catalogs",
	}
	modelsCmd.Add(
		clikit.Unary("list", "List models for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.GetModelCatalog,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), readOnlyAuth),
		clikit.Unary("refresh", "Refresh cached model catalog for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.RefreshModelCatalog,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), writeAuth),
	)

	cmd := &clikit.Command{
		Name:  "provider",
		Short: "Manage LLM providers and model catalogs",
	}
	cmd.Add(
		clikit.Unary("list", "List configured LLM providers", client, llmrequestsv1connect.LlmProviderServiceClient.ListProviders, readOnlyAuth),
		clikit.Unary("get", "Show details for an LLM provider", client, llmrequestsv1connect.LlmProviderServiceClient.GetProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), readOnlyAuth),
		clikit.Unary("test", "Probe connectivity and model health for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.ProbeProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), writeAuth),
		clikit.Unary("transfer-scope", "Transfer provider ownership between user and tenant scope", client, llmrequestsv1connect.LlmProviderServiceClient.TransferProviderScope,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id", "target_scope"), writeAuth),
		clikit.Unary("delete", "Delete an LLM provider", client, llmrequestsv1connect.LlmProviderServiceClient.DeleteProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), destructiveAuth),
		modelsCmd,
	)
	return cmd
}
