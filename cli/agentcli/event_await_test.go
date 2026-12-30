package agentcli

import (
	"slices"
	"testing"
)

func TestEventAwaitAcceptsRevisionBoundAskIDs(t *testing.T) {
	t.Parallel()
	const sess = "asess_01jqq5keq0f00b72qj1z9ar44e"

	for _, ev := range []string{
		"ask:" + sess + ":17:answered",
		"ask:" + sess + ":3:17:answered",
		"terminal:exec_01:exited",
		"session:" + sess + ":complete",
	} {
		req, err := Parse(t.Context(), []string{"event", "await", "--timeout", "10", "--event", ev})
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", ev, err)
		}
		if req.Path != EventAwait || !slices.Equal(req.Events, []string{ev}) {
			t.Fatalf("Parse(%q) = %+v, want event %q", ev, req, ev)
		}
	}

	for _, bad := range []string{
		"ask:" + sess + ":0:17:answered",
		"ask:" + sess + ":03:17:answered",
		"ask:" + sess + ":3:017:answered",
		"ask:" + sess + ":-1:17:answered",
		"ask:" + sess + ":+1:17:answered",
		"ask:" + sess + "::17:answered",
		"ask:" + sess + ":3::17:answered",
		"ask:" + sess + ":999999999999999999999999999:17:answered",
		"ask:" + sess + ":3:999999999999999999999999999:answered",
		"ask:" + sess + ":3:17:extra:answered",
		"ask:" + sess + ":3:17:dismissed",
		"ask:not_a_session:3:17:answered",
	} {
		if _, err := Parse(t.Context(), []string{"event", "await", "--timeout", "10", "--event", bad}); err == nil {
			t.Errorf("Parse(%q) succeeded, want validation error", bad)
		}
	}
}
