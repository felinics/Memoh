package transport_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type spawnProbe struct {
	processStub
	start         func(context.Context) error
	admissionDone <-chan struct{}
	retained      context.Context
}

func (p *spawnProbe) SpawnProcess(ctx context.Context, id public.WorkspaceID, spec public.CommandSpec) (spi.ProcessInfo, error) {
	if err := p.start(ctx); err != nil {
		return spi.ProcessInfo{}, err
	}
	// Model a backend that continues collecting after the RPC returns.
	p.admissionDone = ctx.Done()
	p.retained = context.WithoutCancel(ctx)
	return p.processStub.SpawnProcess(ctx, id, spec)
}

func TestSpawnDoesNotRetainEdgeMetadata(t *testing.T) {
	t.Parallel()
	id := public.NewWorkspaceID()
	member := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	member.TenantStatus = string(iampub.TenantActive)
	member.SessionID = iampub.NewSessionID().String()
	member.CredentialID = member.SessionID
	auth := staticAuth{httpkit.AuthResult{Context: member}}
	p := &spawnProbe{start: context.Context.Err}
	key := testProcessKey(t, id)
	p.info = spi.ProcessInfo{ProcessKey: key}
	client := workspacev1connect.NewProcessControlServiceClient(customerClient(t, transport.NewHandler(&fakeService{}, p), auth))
	req := &pb.SpawnProcessRequest{WorkspaceId: id.String(), Script: "echo hi"}
	_, err := client.SpawnProcess(t.Context(), req)
	retained := p.retained
	if err != nil || retained == nil || p.starts != 1 {
		t.Fatalf("spawn: starts=%d, err=%v", p.starts, err)
	}
	select {
	case <-p.admissionDone:
	default:
		t.Fatal("admission context still active after spawn returned")
	}
	if ac, authErr := authctx.RequireTenant(retained); authErr != nil || !reflect.DeepEqual(ac, member) || retained.Err() != nil {
		t.Fatal("backend lost the authenticated caller after admission ended")
	}
	if httpkit.RequestMetaFromContext(retained) != (httpkit.RequestMeta{}) {
		t.Error("backend retained HTTP request metadata")
	}
}

func TestSpawnPreservesAdmissionCancellationAndMachineIdentity(t *testing.T) {
	t.Parallel()
	tenant, holder := uuid.NewV7(), uuid.NewV7()
	pat := authctxtest.Machine(holder, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), holder
	for name, ac := range map[string]authctx.AuthContext{"personal token": pat, "tenant key": key} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(time.Minute)
				ctx, cancel := context.WithDeadline(authctx.WithContext(t.Context(), ac), deadline)
				defer cancel()
				var attempts int
				p := &spawnProbe{start: func(start context.Context) error {
					attempts++
					got, err := authctx.RequireTenant(start)
					if err != nil || !reflect.DeepEqual(got, ac) {
						t.Fatal("spawn changed the machine principal or its scope")
					}
					if d, ok := start.Deadline(); !ok || !d.Equal(deadline) || start.Err() != nil {
						t.Fatal("spawn lost the caller's deadline or was canceled prematurely")
					}
					cancel()
					synctest.Wait()
					return start.Err()
				}}
				h := transport.NewHandler(&fakeService{}, p)
				req := &pb.SpawnProcessRequest{WorkspaceId: public.NewWorkspaceID().String(), Script: "echo hi"}
				for range 2 {
					if _, err := h.SpawnProcess(ctx, req); !errors.Is(err, context.Canceled) || attempts != 1 {
						t.Fatalf("canceled startup: attempts=%d, err=%v", attempts, err)
					}
				}
			})
		})
	}
}
