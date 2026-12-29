package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	agentsessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestAgentCliE2E(t *testing.T) {
	ctx := t.Context()
	llmStub := harness.StartAgentCLIStubLLM(t, harness.AgentCLIStubLLMOptions{})

	app := harness.StartOSSApp(
		t,
		harness.WithPlainHTTP(),
		harness.WithAgentWorker(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.LocalPassword.Enabled = true
			cfg.LLMRequests.AllowInsecureCustomBaseURL = true
		}),
	)

	// Exercise a real management login, independently of the conversation owner.
	appConn, err := pgx.Connect(ctx, app.Stack.DB.App)
	if err != nil {
		t.Fatalf("connect role_app_tenant for seedlib: %v", err)
	}
	t.Cleanup(func() { _ = appConn.Close(context.WithoutCancel(ctx)) })
	seedSummary, err := seedlib.SeedIAMFixtures(
		ctx,
		seedlib.Conns{App: appConn},
		seedlib.DefaultCoreSpec(seedlib.ProfileMinimal),
		seedlib.ResolveCredentialEnv(app.Stack.API.IAM.CredentialEnvironment),
		time.Now().UTC(),
		seedlib.IAMOptions{},
	)
	if err != nil {
		t.Fatalf("SeedIAMFixtures: %v", err)
	}
	seedTenantTypeID := iampub.TenantIDFromUUID(seedSummary.DevTenantID).String()
	harness.CheckAgentCLIEntrypoints(t, harness.BuildAgentCLIs(t, "../.."), harness.InstallAgentCLI(t, "../.."),
		app.Public.URL, seedSummary.PATToken, seedTenantTypeID)

	// Register two tenant members and an outsider.
	ownerBrowser := app.NewBrowser(t)
	ownerReg := registerPasswordUser(t, ownerBrowser, "agentcli-owner@example.com", selfHostInitialPassword, "CLI Owner", "")
	tenantAID := ownerReg.GetActiveTenantId()
	ownerTenantParsed, err := iampub.ParseTenantID(tenantAID)
	if err != nil {
		t.Fatalf("ParseTenantID(%q): %v", tenantAID, err)
	}
	ownerUserParsed, err := iampub.ParseUserID(ownerReg.GetUser().GetId())
	if err != nil {
		t.Fatalf("ParseUserID(%q): %v", ownerReg.GetUser().GetId(), err)
	}
	ownerTenantUUID := ownerTenantParsed.UUID()
	ownerUserUUID := ownerUserParsed.UUID()

	invResp, err := ownerBrowser.CreateTenantInvitation(harness.BrowserTenantContext(ctx, ownerBrowser, tenantAID), &iamv1.CreateTenantInvitationRequest{
		Email: "agentcli-member@example.com",
		Role:  string(iampub.RoleAdmin),
	})
	invCreated := harness.Must(t, invResp, err)
	inviteToken := extractInviteToken(t, invCreated.GetManualInvitePath())

	memberBrowser := app.NewBrowser(t)
	memberReg := registerPasswordUser(t, memberBrowser, "agentcli-member@example.com", selfHostInitialPassword, "CLI Member", inviteToken)
	memberUserID := memberReg.GetUser().GetId()

	outsiderBrowser := app.NewBrowser(t)
	outsiderReg := registerPasswordUser(t, outsiderBrowser, "agentcli-outsider@example.com", selfHostInitialPassword, "CLI Outsider", "")
	tenantBID := outsiderReg.GetActiveTenantId()

	// Create one healthy stub provider and one failing stub provider in Tenant A.
	provAuthCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		TenantID:       ownerTenantUUID,
		ActorID:        ownerUserUUID,
		Permissions:    []authctx.Permission{agentsessionpub.PermProvidersRead, agentsessionpub.PermProvidersWrite},
	})
	okProv, err := app.Assembly.AgentSession.Providers().CreateProvider(provAuthCtx, llm.CreateProviderInput{
		TenantID:    ownerTenantUUID,
		DisplayName: "OSS Stub OK",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: llmStub.OKBaseURL(), DefaultModel: "local"},
		Models:      []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}, {ID: "local-v2", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("create ok provider: %v", err)
	}
	failProv, err := app.Assembly.AgentSession.Providers().CreateProvider(provAuthCtx, llm.CreateProviderInput{
		TenantID:    ownerTenantUUID,
		DisplayName: "OSS Stub Fail",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: llmStub.FailBaseURL(), DefaultModel: "local"},
		Models:      []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatalf("create fail provider: %v", err)
	}

	sessions := harness.AgentCLISessions{
		Operator: app.Assembly.AgentSession.Operator(), TenantID: ownerTenantUUID, ActorID: ownerUserUUID,
		Owner: ownerBrowser, Connector: app.Public,
	}
	sessions.CheckLifecycle(t, llmStub, memberBrowser, memberUserID, tenantAID, tenantBID,
		okProv.ID.String(), failProv.ID.String(), app.Assembly.Container.NotifyDrain)
}
