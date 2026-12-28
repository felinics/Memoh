package e2e_test

import (
	"fmt"
	"testing"
	"uuid"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
)

func TestAgentSessionAwaitE2E(t *testing.T) {
	t.Run("formal_publisher_dynamic_event_wakeup", testAwaitPublisher)
}

func testAwaitPublisher(t *testing.T) {
	events := harness.AwaitEventsCluster(t, "oss_agent_events_e2e")
	app := harness.StartOSSApp(t, harness.WithPlainHTTP(), harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.LLMRequests.AllowInsecureCustomBaseURL = true
		cfg.IAM.LocalPassword.Enabled = true
		cfg.IAM.Admission.OpenSignup = true
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	}))
	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.Env = app.Stack.API.Env
	cfg.Security = app.Stack.API.Security
	cfg.Redis = app.Stack.API.Redis
	cfg.LLMRequests = app.Stack.API.LLMRequests
	deps := harness.AwaitWorkerDeps(t, events, app.Stack.DB, &cfg)
	worker, err := bootstrap.AssembleAgentWorker(cfg, deps)
	if err != nil {
		t.Fatalf("AssembleAgentWorker: %v", err)
	}
	stack := harness.StartAwaitWorker(t, deps, worker)

	browser := app.NewBrowser(t)
	resp, err := browser.RegisterWithPassword(harness.BrowserContext(t.Context(), browser), &iamv1.RegisterWithPasswordRequest{
		Email:             fmt.Sprintf("await-oss-%s@example.com", uuid.NewV7().String()),
		Password:          "Await-E2E-Strong-Passphrase-2026!",
		DisplayName:       "Await Tester",
		TenantDisplayName: "Await Workspace",
		Locale:            "en-US",
	})
	reg := harness.Must(t, resp, err)
	actor, tenant := reg.GetUser().GetId(), reg.GetActiveTenantId()
	if reg.GetOutcome() == iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED {
		completed := harness.CompletePendingSignup(t, browser, "Await Tester", "Await Workspace")
		actor, tenant = completed.GetUser().GetId(), completed.GetActiveTenantId()
	}
	stack.CheckPublisher(browser, actor, tenant)
}
