package link

import (
	"fmt"
	"math"
	"uuid"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func encodeTarget(route shared.Route, workspace public.WorkspaceID) *forwardingv1.Target {
	return &forwardingv1.Target{
		HolderId: route.Holder.String(), WorkspaceId: workspace.String(),
		CredentialId: route.Credential.String(), StartSequence: route.Start, Epoch: route.Epoch,
	}
}

func decodeTarget(req *forwardingv1.Target) (shared.Route, public.WorkspaceID, bool) {
	holder, holderErr := uuid.Parse(req.GetHolderId())
	workspace, workspaceErr := public.ParseWorkspaceID(req.GetWorkspaceId())
	credential, credentialErr := domain.ParseCredentialID(req.GetCredentialId())
	target := shared.Route{Holder: holder, Credential: credential, Start: req.GetStartSequence(), Epoch: req.GetEpoch()}
	valid := holderErr == nil && workspaceErr == nil && credentialErr == nil &&
		target.ValidForward() && len(req.ProtoReflect().GetUnknown()) == 0
	return target, workspace, valid
}

func callBinding(workspace public.WorkspaceID, route shared.Route) string {
	return fmt.Sprintf("workspace.holder.v3:%s:%s:%s:%d:%d", workspace, route.Holder, route.Credential, route.Start, route.Epoch)
}

func sealPayload(keys *crypto.Keyring, msg proto.Message, binding string) (*forwardingv1.Sealed, error) {
	raw, err := proto.Marshal(msg)
	if err != nil {
		return nil, process.ErrCommandUnreadable
	}
	env, err := keys.Encrypt("workspace.forward:"+string(proto.MessageName(msg)), raw, binding)
	if err != nil || env.V < 1 || env.V > math.MaxInt32 {
		return nil, process.ErrCommandUnreadable
	}
	return &forwardingv1.Sealed{Version: int32(env.V), KeyId: env.Kid, Ciphertext: env.CT}, nil
}

func openPayload(keys *crypto.Keyring, sealed *forwardingv1.Sealed, binding string, msg proto.Message) error {
	if sealed == nil || len(sealed.ProtoReflect().GetUnknown()) != 0 {
		return process.ErrCommandUnreadable
	}
	env := crypto.SealedEnvelope{V: int(sealed.GetVersion()), Kid: sealed.GetKeyId(), CT: sealed.GetCiphertext()}
	raw, err := keys.Decrypt("workspace.forward:"+string(proto.MessageName(msg)), env, binding)
	if err != nil || proto.Unmarshal(raw, msg) != nil || !knownFields(msg.ProtoReflect()) {
		return process.ErrCommandUnreadable
	}
	return nil
}

func knownFields(msg protoreflect.Message) bool {
	if len(msg.GetUnknown()) != 0 {
		return false
	}
	ok := true
	msg.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Message() == nil {
			return true
		}
		if field.IsList() {
			list := value.List()
			for i := 0; ok && i < list.Len(); i++ {
				ok = knownFields(list.Get(i).Message())
			}
		} else {
			ok = knownFields(value.Message())
		}
		return ok
	})
	return ok
}

func validCaller(id uuid.UUID, actorType string, revision int64, scope domain.Caller) bool {
	if id == uuid.Nil() || scope.MemberID == uuid.Nil() || revision < 0 {
		return false
	}
	if scope.Session {
		return !scope.TenantKey && id == scope.MemberID && (actorType == "" || actorType == string(authctx.PlaneCustomer))
	}
	return actorType == "" || actorType == string(authctx.PlaneMachine)
}

func encodeAccess(id uuid.UUID, actorType string, revision int64, scope domain.Caller) *forwardingv1.Access {
	return &forwardingv1.Access{
		PrincipalId: id.String(), ActorType: actorType, Revision: revision,
		MemberId: scope.MemberID.String(), Session: scope.Session, PersonalToken: !scope.Session && !scope.TenantKey,
	}
}

func decodeAccess(a *forwardingv1.Access) (shared.ForwardAccess, error) {
	principal, err := uuid.Parse(a.GetPrincipalId())
	if err != nil {
		return shared.ForwardAccess{}, process.ErrCommandUnreadable
	}
	member, err := uuid.Parse(a.GetMemberId())
	scope := domain.Caller{MemberID: member, Session: a.GetSession(), TenantKey: !a.GetSession() && !a.GetPersonalToken()}
	if err != nil || (a.GetSession() && a.GetPersonalToken()) || !validCaller(principal, a.GetActorType(), a.GetRevision(), scope) {
		return shared.ForwardAccess{}, process.ErrCommandUnreadable
	}
	return shared.ForwardAccess{Principal: principal, Revision: a.GetRevision(), Scope: scope}, nil
}
