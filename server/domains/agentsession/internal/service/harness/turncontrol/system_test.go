package turncontrol_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
)

func TestSystemControlEncodeDecodeAndCompletionSourceDigest(t *testing.T) {
	t.Parallel()

	evA, err := turncontrol.NewEventReadyControl("inst-1", "session:asess_abc:complete", "src-1")
	if err != nil {
		t.Fatalf("NewEventReadyControl(src-1): %v", err)
	}
	evB, err := turncontrol.NewEventReadyControl("inst-1", "session:asess_abc:complete", "src-2")
	if err != nil {
		t.Fatalf("NewEventReadyControl(src-2): %v", err)
	}
	evPlain, err := turncontrol.NewEventReadyControl("inst-1", "terminal:term-1:exited", "")
	if err != nil {
		t.Fatalf("NewEventReadyControl(plain): %v", err)
	}
	toCtrl, err := turncontrol.NewAwaitTimeoutControl("inst-1")
	if err != nil {
		t.Fatalf("NewAwaitTimeoutControl: %v", err)
	}

	tcA, reasonA, err := turncontrol.EncodeSystemControl(evA)
	if err != nil {
		t.Fatalf("EncodeSystemControl(evA): %v", err)
	}
	tcB, _, err := turncontrol.EncodeSystemControl(evB)
	if err != nil {
		t.Fatalf("EncodeSystemControl(evB): %v", err)
	}
	if reasonA != domain.WakeupReasonEventReady {
		t.Fatalf("WakeupReason = %q, want %q", reasonA, domain.WakeupReasonEventReady)
	}
	if tcA.MessageID == tcB.MessageID {
		t.Fatalf("distinct completion_source_id must produce distinct ControlIDs, both got %q", tcA.MessageID)
	}

	decoded, isSys, err := turncontrol.DecodeSystemControl(tcA)
	if err != nil || !isSys {
		t.Fatalf("DecodeSystemControl(tcA) = (%+v, %t, %v)", decoded, isSys, err)
	}
	if decoded.EventReady == nil || decoded.EventReady.CompletionSourceID != "src-1" || decoded.EventReady.InstanceID != "inst-1" {
		t.Fatalf("unexpected decoded EventReady: %+v", decoded.EventReady)
	}

	tcPlain, _, err := turncontrol.EncodeSystemControl(evPlain)
	if err != nil {
		t.Fatalf("EncodeSystemControl(evPlain): %v", err)
	}
	if tcPlain.MessageID == "" || tcPlain.MessageID == tcA.MessageID {
		t.Fatalf("unexpected plain ControlID: %q", tcPlain.MessageID)
	}

	tcTo, reasonTo, err := turncontrol.EncodeSystemControl(toCtrl)
	if err != nil {
		t.Fatalf("EncodeSystemControl(toCtrl): %v", err)
	}
	if reasonTo != domain.WakeupReasonAwaitTimeout {
		t.Fatalf("timeout WakeupReason = %q, want %q", reasonTo, domain.WakeupReasonAwaitTimeout)
	}
	decodedTo, isSys, err := turncontrol.DecodeSystemControl(tcTo)
	if err != nil || !isSys || decodedTo.AwaitTimeout == nil || decodedTo.AwaitTimeout.InstanceID != "inst-1" || decodedTo.AwaitTimeout.Dynamic {
		t.Fatalf("DecodeSystemControl(tcTo) = (%+v, %t, %v)", decodedTo, isSys, err)
	}

	dynToCtrl, err := turncontrol.NewDynamicAwaitTimeoutControl("inst-1")
	if err != nil {
		t.Fatalf("NewDynamicAwaitTimeoutControl: %v", err)
	}
	tcDynTo, _, err := turncontrol.EncodeSystemControl(dynToCtrl)
	if err != nil {
		t.Fatalf("EncodeSystemControl(dynToCtrl): %v", err)
	}
	if tcDynTo.MessageID != tcTo.MessageID {
		t.Fatalf("dynamic timeout ControlID = %q, want same instance digest %q", tcDynTo.MessageID, tcTo.MessageID)
	}
	decodedDynTo, isSys, err := turncontrol.DecodeSystemControl(tcDynTo)
	if err != nil || !isSys || decodedDynTo.AwaitTimeout == nil || !decodedDynTo.AwaitTimeout.Dynamic {
		t.Fatalf("DecodeSystemControl(tcDynTo) = (%+v, %t, %v), want Dynamic=true", decodedDynTo, isSys, err)
	}

	// Regular customer input returns (_, false, nil).
	_, isSys, err = turncontrol.DecodeSystemControl(store.TurnControl{Payload: `{"text":"hello"}`})
	if err != nil || isSys {
		t.Fatalf("DecodeSystemControl(customer) = (isSys=%t, err=%v), want (false, nil)", isSys, err)
	}

	// Invalid payloads cannot override the scope of the delivery.
	for _, payload := range []string{`{"text":"hello","system":{"kind":"await_timeout","await_timeout":{"instance_id":"inst-1"}}}`, `{`} {
		for _, system := range []bool{true, false} {
			entry := store.TurnControl{Scope: store.ScopeClient, Payload: payload}
			if system {
				entry.Scope = store.ScopeSystem
			}
			if _, isSys, err = turncontrol.DecodeSystemControl(entry); err == nil || isSys != system {
				t.Fatalf("invalid payload with scope %v: isSys=%t, err=%v", entry.Scope, isSys, err)
			}
		}
	}
}

func TestScheduleDeliverySystemControlEncodeDecode(t *testing.T) {
	t.Parallel()

	id := uuid.NewV7()
	ctrl1, err := turncontrol.NewScheduleDeliveryControl(id, 1)
	if err != nil {
		t.Fatalf("NewScheduleDeliveryControl(1): %v", err)
	}
	ctrl2, err := turncontrol.NewScheduleDeliveryControl(id, 2)
	if err != nil {
		t.Fatalf("NewScheduleDeliveryControl(2): %v", err)
	}
	tc1, reason, err := turncontrol.EncodeSystemControl(ctrl1)
	if err != nil {
		t.Fatalf("EncodeSystemControl(1): %v", err)
	}
	if reason != domain.WakeupReasonSteer {
		t.Fatalf("WakeupReason = %q, want %q", reason, domain.WakeupReasonSteer)
	}
	if !store.IsInternalID(tc1.MessageID) {
		t.Fatalf("MessageID %q must be an internal system ID", tc1.MessageID)
	}
	tc2, _, err := turncontrol.EncodeSystemControl(ctrl2)
	if err != nil {
		t.Fatalf("EncodeSystemControl(2): %v", err)
	}
	if tc1.MessageID == tc2.MessageID {
		t.Fatalf("distinct fire sequences must produce distinct ControlIDs, both got %q", tc1.MessageID)
	}
	decoded, isSys, err := turncontrol.DecodeSystemControl(tc1)
	if err != nil || !isSys || decoded.ScheduleDelivery == nil || decoded.ScheduleDelivery.ScheduleID != id || decoded.ScheduleDelivery.FireSeq != 1 {
		t.Fatalf("DecodeSystemControl = (%+v, %t, %v)", decoded, isSys, err)
	}
	if _, err := turncontrol.NewScheduleDeliveryControl(uuid.Nil(), 1); err == nil {
		t.Fatal("expected nil schedule ID to be rejected")
	}
	if _, err := turncontrol.NewScheduleDeliveryControl(id, 0); err == nil {
		t.Fatal("expected non-positive fire_seq to be rejected")
	}
}
