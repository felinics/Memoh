package eventbus_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestAskAnsweredAtRevisionBijectionAndLegacyCompat(t *testing.T) {
	t.Parallel()

	sess := public.NewSessionID()

	rev0, err := eventbus.AskAnsweredAt(sess, 0, 17)
	if err != nil {
		t.Fatalf("AskAnsweredAt(0): %v", err)
	}
	legacy, err := eventbus.AskAnswered(sess, 17)
	if err != nil {
		t.Fatalf("AskAnswered: %v", err)
	}
	if rev0 != legacy {
		t.Fatalf("revision-0 AskAnsweredAt mismatch: %+v != %+v", rev0, legacy)
	}
	wantRev0 := "ask:" + sess.String() + ":17:answered"
	if rev0.String() != wantRev0 {
		t.Fatalf("rev0.String() = %q, want %q", rev0.String(), wantRev0)
	}
	if gotRev, ok := rev0.RevertClock(); !ok || gotRev != 0 {
		t.Fatalf("rev0.RevertClock() = (%d, %t), want (0, true)", gotRev, ok)
	}

	rev3, err := eventbus.AskAnsweredAt(sess, 3, 17)
	if err != nil {
		t.Fatalf("AskAnsweredAt(3): %v", err)
	}
	if rev3 == rev0 {
		t.Fatal("positive revision must produce a distinct DynamicEventID")
	}
	wantRev3 := "ask:" + sess.String() + ":3:17:answered"
	if rev3.String() != wantRev3 {
		t.Fatalf("rev3.String() = %q, want %q", rev3.String(), wantRev3)
	}
	if gotRev, ok := rev3.RevertClock(); !ok || gotRev != 3 {
		t.Fatalf("rev3.RevertClock() = (%d, %t), want (3, true)", gotRev, ok)
	}
	if gotAsk, ok := rev3.AskID(); !ok || gotAsk != 17 {
		t.Fatalf("rev3.AskID() = (%d, %t), want (17, true)", gotAsk, ok)
	}
	if gotSess, ok := rev3.SessionID(); !ok || gotSess != sess {
		t.Fatalf("rev3.SessionID() = (%v, %t), want (%v, true)", gotSess, ok, sess)
	}

	for _, id := range []eventbus.DynamicEventID{rev0, rev3} {
		raw := id.String()
		parsed, parseErr := eventbus.ParseDynamicEventID(raw)
		if parseErr != nil || parsed != id || parsed.String() != raw {
			t.Fatalf("round-trip failed for %q: parsed=%+v err=%v", raw, parsed, parseErr)
		}
		if vErr := id.Validate(); vErr != nil {
			t.Fatalf("Validate(%q): %v", raw, vErr)
		}
	}

	term, _ := eventbus.TerminalExited("term-1")
	if _, ok := term.RevertClock(); ok {
		t.Fatal("TerminalExited must not report a RevertClock")
	}
	comp, _ := eventbus.SessionCompleted(sess)
	if _, ok := comp.RevertClock(); ok {
		t.Fatal("SessionCompleted must not report a RevertClock")
	}
}

func TestAskAnsweredAtRejectsInvalidRevisions(t *testing.T) {
	t.Parallel()

	sess := public.NewSessionID()
	if _, err := eventbus.AskAnsweredAt(public.SessionID{}, 2, 1); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero session err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.AskAnsweredAt(sess, -1, 1); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("negative revert clock err = %v, want ErrInvalidEventID", err)
	}
	if _, err := eventbus.AskAnsweredAt(sess, 1, 0); !errors.Is(err, eventbus.ErrInvalidEventID) {
		t.Fatalf("zero ask_id err = %v, want ErrInvalidEventID", err)
	}

	invalid := []string{
		"ask:" + sess.String() + ":0:17:answered",
		"ask:" + sess.String() + ":03:17:answered",
		"ask:" + sess.String() + ":3:017:answered",
		"ask:" + sess.String() + ":-3:17:answered",
		"ask:" + sess.String() + ":+3:17:answered",
		"ask:" + sess.String() + "::17:answered",
		"ask:" + sess.String() + ":3::17:answered",
		"ask:" + sess.String() + ":999999999999999999999999999:17:answered",
		"ask:" + sess.String() + ":3:999999999999999999999999999:answered",
		"ask:" + sess.String() + ":3:17:dismissed",
		"ask:" + sess.String() + ":3:17:extra:answered",
		"ask:not_a_session:3:17:answered",
		"ask:" + sess.String() + ":" + strings.Repeat("9", eventbus.MaxDynamicEventIDBytes) + ":17:answered",
	}
	for _, raw := range invalid {
		if _, err := eventbus.ParseDynamicEventID(raw); !errors.Is(err, eventbus.ErrInvalidEventID) {
			t.Errorf("ParseDynamicEventID(%q) err = %v, want ErrInvalidEventID", raw, err)
		}
	}
}
