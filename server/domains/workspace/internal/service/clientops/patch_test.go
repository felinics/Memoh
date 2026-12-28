package clientops

import (
	"context"
	"strings"
	"testing"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type patchDispatch struct {
	call      sessionpub.Invocation
	workspace public.WorkspaceID
	access    shared.ForwardAccess
}

type patchAuthority struct {
	sessionpub.ClientAuthority
	call   sessionpub.Invocation
	intent sessionpub.PatchIntent
	stale  bool
	claims int
}

func (a *patchAuthority) ResolvePatch(ctx context.Context, call sessionpub.Invocation) (sessionpub.PatchIntent, func(context.Context) error, error) {
	if _, login := authctx.FromContext(ctx); login || call != a.call {
		return sessionpub.PatchIntent{}, nil, shared.Forbidden()
	}
	return a.intent, func(ctx context.Context) error {
		if a.stale {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}

func (a *patchAuthority) ClaimDispatch(_ context.Context, call sessionpub.Invocation) error {
	a.claims++
	if a.claims != 1 || call != a.call {
		return shared.Forbidden()
	}
	return nil
}

func (a *patchAuthority) holder(t *testing.T) *Handler {
	t.Helper()
	h := New(nil, nil, a)
	t.Cleanup(h.Drain)
	return h
}

func pendingPatch() (*patchAuthority, patchDispatch, filesystem.Request) {
	workspace, actor := public.NewWorkspaceID(), uuid.NewV7()
	a := &patchAuthority{
		call: sessionpub.Invocation{
			TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: workspace,
			InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
		},
		intent: sessionpub.PatchIntent{ActorID: actor, Directory: "alpha", Patch: "*** Begin Patch\n*** Add File: x\n+one\n*** End Patch"},
	}
	p := patchDispatch{call: a.call, workspace: workspace, access: shared.ForwardAccess{
		Tenant: a.call.TenantID, Principal: actor,
		Scope: domain.Caller{MemberID: actor, Session: true},
	}}
	req := filesystem.Request{Action: filesystem.ApplyPatch, Directories: []string{a.intent.Directory}, Data: []byte(a.intent.Patch)}
	return a, p, req
}

func TestClientPatchBindsOnlyTheOriginalMutation(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*patchDispatch, *filesystem.Request){
		"execution ID":     func(p *patchDispatch, _ *filesystem.Request) { p.call.DispatchID = public.NewExecutionID().String() },
		"other dispatch":   func(p *patchDispatch, _ *filesystem.Request) { p.call.DispatchID = uuid.NewV7().String() },
		"other instance":   func(p *patchDispatch, _ *filesystem.Request) { p.call.InstanceID = uuid.NewV7().String() },
		"workspace":        func(p *patchDispatch, _ *filesystem.Request) { p.workspace = public.NewWorkspaceID() },
		"no session":       func(p *patchDispatch, _ *filesystem.Request) { p.access.Scope.Session = false },
		"other tenant":     func(p *patchDispatch, _ *filesystem.Request) { p.access.Tenant = uuid.NewV7() },
		"different member": func(p *patchDispatch, _ *filesystem.Request) { p.access.Scope.MemberID = uuid.NewV7() },
		"new revision":     func(_ *patchDispatch, r *filesystem.Request) { r.AccessRevision++ },
		"new lease":        func(p *patchDispatch, _ *filesystem.Request) { p.call.WorkerFence = strings.Repeat("b", 64) },
		"directory":        func(_ *patchDispatch, r *filesystem.Request) { r.Directories = []string{"beta"} },
		"directory chain":  func(_ *patchDispatch, r *filesystem.Request) { r.Directories = []string{"alpha", "."} },
		"root":             func(_ *patchDispatch, r *filesystem.Request) { r.Directories = nil },
		"changed patch":    func(_ *patchDispatch, r *filesystem.Request) { r.Data = append(r.Data, '\n') },
		"ordinary write":   func(_ *patchDispatch, r *filesystem.Request) { r.Action, r.Path = filesystem.Write, "x" },
	} {
		t.Run(name, func(t *testing.T) {
			a, p, req := pendingPatch()
			s := a.holder(t)
			change(&p, &req)
			err := s.CheckClientPatch(t.Context(), p.call, p.access, p.workspace, req, func(context.Context) error { return nil })
			if err == nil || a.claims != 0 {
				t.Fatalf("substituted file request: claims=%d err=%v", a.claims, err)
			}
		})
	}
}

func TestClientPatchFencesTheSingleHolderSend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		revoke, handoff, claims int
	}{
		{name: "original dispatch", claims: 1},
		{name: "revoked before claim", revoke: 1},
		{name: "handoff waiting for target", handoff: 1},
		{name: "revoked during claim", revoke: 2, claims: 1},
		{name: "handoff after claim", handoff: 2, claims: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, req := pendingPatch()
			s := a.holder(t)
			checks := 0
			check := func(ctx context.Context) error {
				if _, login := authctx.FromContext(ctx); login || checks != a.claims {
					t.Fatal("expected a workload target check on both sides of the claim")
				}
				checks++
				a.stale = checks == tc.handoff
				if checks == tc.revoke {
					return public.ErrAccessRevoked
				}
				return nil
			}
			err := s.CheckClientPatch(t.Context(), p.call, p.access, p.workspace, req, check)
			if (err == nil) != (tc.revoke == 0 && tc.handoff == 0) || a.claims != tc.claims || checks != 1+tc.claims {
				t.Fatalf("target checks=%d claims=%d err=%v", checks, a.claims, err)
			}
			if a.claims > 0 {
				a.stale = false
				other := a.holder(t)
				if other.CheckClientPatch(t.Context(), p.call, p.access, p.workspace, req, func(context.Context) error { return nil }) == nil {
					t.Fatal("another holder repeated a claimed patch")
				}
			}
		})
	}
}
