package eventbus_test

import (
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestDynamicEventIDConstructorsGettersAndStrictBijection(t *testing.T) {
	t.Parallel()

	sess := public.NewSessionID()

	termID, err := eventbus.TerminalExited("term-opaque-01")
	if err != nil {
		t.Fatalf("TerminalExited: %v", err)
	}
	if termID.Kind() != eventbus.KindTerminalExited || termID.IsCompletion() || termID.IsZero() {
		t.Fatalf("unexpected terminal metadata: %+v", termID)
	}
	if got, ok := termID.TerminalID(); !ok || got != "term-opaque-01" {
		t.Fatalf("TerminalID() = (%q, %t), want (term-opaque-01, true)", got, ok)
	}
	if _, ok := termID.SessionID(); ok {
		t.Fatal("TerminalExited must not report a SessionID")
	}
	if _, ok := termID.AskID(); ok {
		t.Fatal("TerminalExited must not report an AskID")
	}
	wantTermRaw := "terminal:term-opaque-01:exited"
	if termID.String() != wantTermRaw {
		t.Fatalf("TerminalExited.String() = %q, want %q", termID.String(), wantTermRaw)
	}

	askID, err := eventbus.AskAnswered(sess, 42)
	if err != nil {
		t.Fatalf("AskAnswered: %v", err)
	}
	if askID.Kind() != eventbus.KindAskAnswered || askID.IsCompletion() {
		t.Fatalf("unexpected ask metadata: %+v", askID)
	}
	if gotSess, ok := askID.SessionID(); !ok || gotSess != sess {
		t.Fatalf("AskAnswered.SessionID() = (%v, %t), want (%v, true)", gotSess, ok, sess)
	}
	if gotAsk, ok := askID.AskID(); !ok || gotAsk != 42 {
		t.Fatalf("AskAnswered.AskID() = (%d, %t), want (42, true)", gotAsk, ok)
	}
	wantAskRaw := "ask:" + sess.String() + ":42:answered"
	if askID.String() != wantAskRaw {
		t.Fatalf("AskAnswered.String() = %q, want %q", askID.String(), wantAskRaw)
	}

	compID, err := eventbus.SessionCompleted(sess)
	if err != nil {
		t.Fatalf("SessionCompleted: %v", err)
	}
	if compID.Kind() != eventbus.KindSessionCompleted || !compID.IsCompletion() {
		t.Fatalf("unexpected completion metadata: %+v", compID)
	}
	if gotSess, ok := compID.SessionID(); !ok || gotSess != sess {
		t.Fatalf("SessionCompleted.SessionID() = (%v, %t), want (%v, true)", gotSess, ok, sess)
	}
	wantCompRaw := "session:" + sess.String() + ":complete"
	if compID.String() != wantCompRaw {
		t.Fatalf("SessionCompleted.String() = %q, want %q", compID.String(), wantCompRaw)
	}

	// Strict bijection: Parse(id.String()) == id and Parse(raw).String() == raw.
	for _, id := range []eventbus.DynamicEventID{termID, askID, compID} {
		raw := id.String()
		parsed, parseErr := eventbus.ParseDynamicEventID(raw)
		if parseErr != nil {
			t.Fatalf("ParseDynamicEventID(%q): %v", raw, parseErr)
		}
		if parsed != id || parsed.String() != raw {
			t.Fatalf("bijection broken for %q: parsed=%+v str=%q", raw, parsed, parsed.String())
		}
		encoded, mErr := id.MarshalText()
		if mErr != nil || string(encoded) != raw {
			t.Fatalf("MarshalText(%q) = (%q, %v)", raw, string(encoded), mErr)
		}
		var decoded eventbus.DynamicEventID
		if uErr := decoded.UnmarshalText(encoded); uErr != nil || decoded != id {
			t.Fatalf("UnmarshalText(%q) = (%+v, %v), want %+v", raw, decoded, uErr, id)
		}
	}
}

func TestDynamicEventIDRejectsMalformedAndNonCanonicalInputs(t *testing.T) {
	t.Parallel()

	sess := public.NewSessionID()
	maxTermSeg := strings.Repeat("a", eventbus.MaxDynamicEventIDBytes-len("terminal::exited"))
	if _, err := eventbus.TerminalExited(maxTermSeg); err != nil {
		t.Fatalf("exact max byte length terminal ID failed: %v", err)
	}
	if _, err := eventbus.TerminalExited(maxTermSeg + "b"); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("oversized terminal ID err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.TerminalExited("a:b"); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("colon in terminal ID err = %v, want ErrInvalidEventID", err)
	}
	badUTF8Seg := "bad-\xff-seg"
	if _, err := eventbus.TerminalExited(badUTF8Seg); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("invalid UTF-8 terminal ID err = %v, want ErrInvalidEventID", err)
	}
	var badDecoded eventbus.DynamicEventID
	if err := badDecoded.UnmarshalText([]byte("terminal:" + badUTF8Seg + ":exited")); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("UnmarshalText invalid UTF-8 err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.AskAnswered(public.SessionID{}, 1); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero session ask err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.AskAnswered(sess, 0); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero ask_id err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.AskAnswered(sess, -5); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("negative ask_id err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.SessionCompleted(public.SessionID{}); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero session completion err = %v, want ErrInvalidEventID", err)
	}

	invalidRaw := []string{
		"",
		"   ",
		" terminal:abc:exited",
		"terminal:abc:exited ",
		"terminal:a b:exited",
		"terminal:a\x00b:exited",
		"terminal::exited",
		"terminal:" + sess.String() + ":key:exited", // old multi-segment format must be rejected
		"terminal:abc:started",
		"ask:" + sess.String() + ":01:answered", // leading zero rejected
		"ask:" + sess.String() + ":0:answered",
		"ask:" + sess.String() + ":+1:answered",
		"ask:" + sess.String() + ":-1:answered",
		"ask:" + sess.String() + ":999999999999999999999999999:answered",
		"ask:not_a_session:1:answered",
		"ask:" + sess.String() + ":1:dismissed",
		"session:" + sess.String() + ":stopped", // arbitrary session:<id>:<action> rejected
		"session:" + sess.String() + ":complete:extra",
		"session:not_a_session:complete",
		"unknown:foo:bar",
		"terminal:" + strings.Repeat("x", eventbus.MaxDynamicEventIDBytes) + ":exited",
	}
	for _, raw := range invalidRaw {
		if _, err := eventbus.ParseDynamicEventID(raw); !errors.Is(err, eventbus.ErrInvalidEventID) {
			t.Errorf("ParseDynamicEventID(%q) err = %v, want ErrInvalidEventID", raw, err)
		}
	}

	var zero eventbus.DynamicEventID
	if err := zero.Validate(); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero.Validate() err = %v, want ErrInvalidEventID", err)
	}
}

func TestOccurRequestValidationRejectsExternalSessionCompletion(t *testing.T) {
	t.Parallel()

	tenant := uuid.NewV7()
	sess := public.NewSessionID()
	termID, _ := eventbus.TerminalExited("term-1")
	askID, _ := eventbus.AskAnswered(sess, 7)
	compID, _ := eventbus.SessionCompleted(sess)

	// External dynamic events with empty or valid JSON payloads pass.
	for _, req := range []eventbus.OccurRequest{
		{TenantID: tenant, EventID: termID},
		{TenantID: tenant, EventID: termID, Payload: jsontext.Value(`{"exit_code":0}`)},
		{TenantID: tenant, EventID: askID, Payload: jsontext.Value(`{"approved":true}`)},
	} {
		if err := req.Validate(); err != nil {
			t.Fatalf("valid OccurRequest(%+v) failed: %v", req, err)
		}
	}

	// External publishing of SessionCompleted MUST be rejected explicitly.
	compReq := eventbus.OccurRequest{
		TenantID: tenant,
		EventID:  compID,
		Payload:  jsontext.Value(`{"outcome":"success"}`),
	}
	if err := compReq.Validate(); !errors.Is(err, eventbus.ErrUnsupportedEventKind) {
		t.Fatalf("SessionCompleted OccurRequest.Validate() err = %v, want ErrUnsupportedEventKind", err)
	}

	// Missing tenant, zero EventID, JSON null, malformed JSON, trailing JSON tokens all fail.
	if err := (eventbus.OccurRequest{EventID: termID}).Validate(); !errors.Is(err, eventbus.ErrInvalidRequest) {
		t.Fatalf("nil tenant err = %v, want ErrInvalidRequest", err)
	}
	if err := (eventbus.OccurRequest{TenantID: tenant}).Validate(); !errors.Is(err, eventbus.ErrInvalidRequest) {
		t.Fatalf("zero EventID err = %v, want ErrInvalidRequest", err)
	}
	for _, badPayload := range []jsontext.Value{
		jsontext.Value(`null`),
		jsontext.Value(`{invalid`),
		jsontext.Value(`{} {}`),
	} {
		req := eventbus.OccurRequest{TenantID: tenant, EventID: termID, Payload: badPayload}
		if err := req.Validate(); !errors.Is(err, eventbus.ErrInvalidPayload) {
			t.Errorf("bad payload %q err = %v, want ErrInvalidPayload", string(badPayload), err)
		}
	}
}
