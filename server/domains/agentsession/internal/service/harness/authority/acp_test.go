package authority

import (
	"errors"
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type acpTestFixture struct {
	target     public.ACPOpenRequest
	binding    public.BindingRequest
	providerID llm.ProviderID
	verified   verifiedBinding
	view       store.ProviderView
}

func acpFixture(t *testing.T) acpTestFixture {
	t.Helper()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sessionID := public.NewSessionID()
	wsID, err := workspace.ParseWorkspaceID(workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	providerID := llm.NewProviderID()
	fence := store.TurnLease{Token: uuid.NewV4().String()}.WorkerFence()
	return acpTestFixture{
		target: public.ACPOpenRequest{
			TenantID: tenant, ActorID: uuid.NewV7(), SessionID: sessionID, WorkspaceID: wsID,
			Directory: "/untrusted/path", Command: "/bin/sh", Args: []string{"-c", "evil"},
			Env: []string{"SECRET=forged"}, WorkerFence: fence, ExpectedProviderID: providerID.String(),
			ExpectedTurnClock: 2, ExpectedRevertClock: 1,
		},
		binding:    public.BindingRequest{TenantID: tenant, SessionID: sessionID, WorkspaceID: wsID, WorkerFence: fence},
		providerID: providerID,
		verified: verifiedBinding{
			session:   domain.Session{ID: sessionID, TenantID: tenant, TurnOpen: true, TurnClock: 2, RevertClock: 1},
			owner:     store.TurnOwner{ActorID: actor, ConversationID: conv},
			directory: "workspace/app",
		},
		view: store.ProviderView{
			ID: providerID, TenantID: tenant, OwnerScope: llm.OwnerScopeTenant, Protocol: llm.ProtocolACP,
			ConfigJSON: []byte(`{"environment_id":"` + workspaceID + `","command":"codex-acp","args":["--stdio","--safe"]}`),
			ModelsJSON: []byte(`null`), AuthMode: llm.AuthModeNone, Enabled: true,
		},
	}
}

func requireAppErr(t *testing.T, err error, kind apperr.Kind, code string) {
	t.Helper()
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != kind || ae.Code != code {
		t.Fatalf("expected error (%v, %s), got %v", kind, code, err)
	}
}

func TestParseACPTarget(t *testing.T) {
	t.Parallel()
	fix := acpFixture(t)
	target, wantBinding, wantProvider := fix.target, fix.binding, fix.providerID
	wantFence := domain.SessionFence{TurnClock: fix.verified.session.TurnClock, RevertClock: fix.verified.session.RevertClock}
	if gotB, gotP, gotF, err := parseACPTarget(target); err != nil || gotB != wantBinding || gotP != wantProvider || gotF != wantFence {
		t.Fatalf("parseACPTarget valid: (%+v, %s, %+v, %v)", gotB, gotP, gotF, err)
	}
	for name, mutate := range map[string]func(*public.ACPOpenRequest){
		"missing tenant":        func(r *public.ACPOpenRequest) { r.TenantID = uuid.Nil() },
		"missing session":       func(r *public.ACPOpenRequest) { r.SessionID = public.SessionID{} },
		"missing workspace":     func(r *public.ACPOpenRequest) { r.WorkspaceID = workspace.WorkspaceID{} },
		"empty fence":           func(r *public.ACPOpenRequest) { r.WorkerFence = "" },
		"short fence":           func(r *public.ACPOpenRequest) { r.WorkerFence = r.WorkerFence[:63] },
		"non-hex fence":         func(r *public.ACPOpenRequest) { r.WorkerFence = "z" + r.WorkerFence[1:] },
		"raw token as fence":    func(r *public.ACPOpenRequest) { r.WorkerFence = uuid.NewV4().String() },
		"empty provider":        func(r *public.ACPOpenRequest) { r.ExpectedProviderID = "" },
		"zero provider":         func(r *public.ACPOpenRequest) { r.ExpectedProviderID = (llm.ProviderID{}).String() },
		"wrong prefix":          func(r *public.ACPOpenRequest) { r.ExpectedProviderID = workspaceID },
		"malformed provider":    func(r *public.ACPOpenRequest) { r.ExpectedProviderID = "llmp_invalid" },
		"trailing whitespace":   func(r *public.ACPOpenRequest) { r.ExpectedProviderID += " " },
		"negative turn clock":   func(r *public.ACPOpenRequest) { r.ExpectedTurnClock = -1 },
		"negative revert clock": func(r *public.ACPOpenRequest) { r.ExpectedRevertClock = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := target
			mutate(&req)
			gotB, gotP, gotF, err := parseACPTarget(req)
			requireDenied(t, err)
			if gotB != (public.BindingRequest{}) || !gotP.IsZero() || gotF != (domain.SessionFence{}) {
				t.Fatalf("denied target leaked values: %+v, %s, %+v", gotB, gotP, gotF)
			}
		})
	}
}

func TestBuildACPOpenRequestUsesAuthoritativeFieldsOnly(t *testing.T) {
	t.Parallel()
	fix := acpFixture(t)
	bindingReq, providerID, verified, view := fix.binding, fix.providerID, fix.verified, fix.view
	got, err := buildACPOpenRequest(bindingReq, providerID, verified, view)
	if err != nil {
		t.Fatalf("buildACPOpenRequest: %v", err)
	}
	if got.TenantID != verified.session.TenantID || got.ActorID != verified.owner.ActorID ||
		got.SessionID != verified.session.ID || got.WorkspaceID != bindingReq.WorkspaceID ||
		got.Directory != "workspace/app" || got.Command != "codex-acp" ||
		!slices.Equal(got.Args, []string{"--stdio", "--safe"}) || got.Env != nil ||
		got.WorkerFence != bindingReq.WorkerFence || got.ExpectedProviderID != providerID.String() ||
		got.ExpectedTurnClock != verified.session.TurnClock || got.ExpectedRevertClock != verified.session.RevertClock {
		t.Fatalf("unexpected resolved ACP request: %+v", got)
	}
	verifiedBlank := verified
	verifiedBlank.directory = "   "
	if gotBlank, blankErr := buildACPOpenRequest(bindingReq, providerID, verifiedBlank, view); blankErr != nil || gotBlank.Directory != "." {
		t.Fatalf("expected '.' fallback directory, got %q, err=%v", gotBlank.Directory, blankErr)
	}
	ownerID := verified.owner.ActorID
	userView := view
	userView.OwnerScope, userView.OwnerUserID = llm.OwnerScopeUser, &ownerID
	if gotUser, userErr := buildACPOpenRequest(bindingReq, providerID, verified, userView); userErr != nil || gotUser.ActorID != ownerID {
		t.Fatalf("expected user-scoped ACP resolution for owner, got %+v, err=%v", gotUser, userErr)
	}
}

func TestBuildACPOpenRequestRejectsInvalidProviderState(t *testing.T) {
	t.Parallel()
	fix := acpFixture(t)
	bindingReq, providerID, verified, view := fix.binding, fix.providerID, fix.verified, fix.view
	otherUser, nilUser := uuid.NewV7(), uuid.Nil()
	otherWS := workspace.NewWorkspaceID().String()
	cases := []struct {
		name   string
		mutate func(*store.ProviderView, *verifiedBinding)
		kind   apperr.Kind
		code   string
	}{
		{"tenant mismatch", func(v *store.ProviderView, _ *verifiedBinding) { v.TenantID = uuid.NewV7() }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"provider id mismatch", func(v *store.ProviderView, _ *verifiedBinding) { v.ID = llm.NewProviderID() }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"disabled provider", func(v *store.ProviderView, _ *verifiedBinding) { v.Enabled = false }, apperr.KindPrecondition, llm.CodeProviderDisabled},
		{"wrong protocol", func(v *store.ProviderView, _ *verifiedBinding) { v.Protocol = llm.ProtocolResponses }, apperr.KindPrecondition, public.CodeInvalidInput},
		{"user provider owned by another actor", func(v *store.ProviderView, _ *verifiedBinding) {
			v.OwnerScope, v.OwnerUserID = llm.OwnerScopeUser, &otherUser
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"user provider with nil owner", func(v *store.ProviderView, _ *verifiedBinding) {
			v.OwnerScope, v.OwnerUserID = llm.OwnerScopeUser, nil
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"user provider with zero owner and zero actor", func(v *store.ProviderView, b *verifiedBinding) {
			v.OwnerScope, v.OwnerUserID, b.owner.ActorID = llm.OwnerScopeUser, &nilUser, uuid.Nil()
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"disabled user provider hides disabled state from non-owner", func(v *store.ProviderView, _ *verifiedBinding) {
			v.Enabled, v.OwnerScope, v.OwnerUserID = false, llm.OwnerScopeUser, &otherUser
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"empty owner scope fails closed", func(v *store.ProviderView, _ *verifiedBinding) { v.OwnerScope = "" }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"tenant provider with stray owner user id fails closed", func(v *store.ProviderView, _ *verifiedBinding) { v.OwnerUserID = &otherUser }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"environment mismatch", func(v *store.ProviderView, _ *verifiedBinding) {
			v.ConfigJSON = []byte(`{"environment_id":"` + otherWS + `","command":"codex-acp"}`)
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"invalid environment id", func(v *store.ProviderView, _ *verifiedBinding) {
			v.ConfigJSON = []byte(`{"environment_id":"not-a-workspace","command":"codex-acp"}`)
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"blank command", func(v *store.ProviderView, _ *verifiedBinding) {
			v.ConfigJSON = []byte(`{"environment_id":"` + workspaceID + `","command":"   "}`)
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"command with nul byte", func(v *store.ProviderView, _ *verifiedBinding) {
			v.ConfigJSON = []byte(`{"environment_id":"` + workspaceID + `","command":"codex\u0000acp"}`)
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"arg with nul byte", func(v *store.ProviderView, _ *verifiedBinding) {
			v.ConfigJSON = []byte(`{"environment_id":"` + workspaceID + `","command":"codex-acp","args":["ok\u0000bad"]}`)
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, b := view, verified
			tc.mutate(&v, &b)
			got, err := buildACPOpenRequest(bindingReq, providerID, b, v)
			requireAppErr(t, err, tc.kind, tc.code)
			if got.ActorID != uuid.Nil() || got.Command != "" || len(got.Args) != 0 || len(got.Env) != 0 || got.Directory != "" {
				t.Fatalf("rejected ACP resolution leaked fields: %+v", got)
			}
		})
	}
}

func TestResolveACPUnconfiguredResolver(t *testing.T) {
	t.Parallel()
	fix := acpFixture(t)
	target := fix.target
	var nilResolver *Resolver
	got, recheck, err := nilResolver.ResolveACP(t.Context(), target)
	requireAppErr(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
	if got.ActorID != uuid.Nil() || got.Command != "" || recheck != nil {
		t.Fatalf("unconfigured resolver returned request or check: %+v, hasRecheck=%t", got, recheck != nil)
	}
	bad := target
	bad.WorkerFence = ""
	got, recheck, err = nilResolver.ResolveACP(t.Context(), bad)
	requireDenied(t, err)
	if got.ActorID != uuid.Nil() || got.Command != "" || recheck != nil {
		t.Fatalf("invalid target returned request or check: %+v, hasRecheck=%t", got, recheck != nil)
	}
}
