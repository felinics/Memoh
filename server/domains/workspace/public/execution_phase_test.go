package public_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestExecutionPhaseRoundTrip(t *testing.T) {
	t.Parallel()
	type report struct {
		Phase public.ExecutionPhase `json:"phase,omitzero"`
	}
	if data, err := json.Marshal(report{}); err != nil || string(data) != `{}` {
		t.Fatalf("missing summary produced a phase: %s, %v", data, err)
	}
	for _, tc := range []struct {
		phase public.ExecutionPhase
		name  string
	}{
		{public.ExecutionPhaseRegistered, "registered"},
		{public.ExecutionPhaseStartUnconfirmed, "start_unconfirmed"},
		{public.ExecutionPhaseRunning, "running"},
		{public.ExecutionPhaseFinished, "finished"},
		{public.ExecutionPhaseOutcomeUnknown, "outcome_unknown"},
	} {
		text, err := tc.phase.MarshalText()
		if err != nil || string(text) != tc.name || tc.phase.String() != tc.name {
			t.Fatalf("phase %d encoded as %q, %v; want %q", tc.phase, text, err, tc.name)
		}
		var phase public.ExecutionPhase
		if err = phase.UnmarshalText(text); err != nil || phase != tc.phase {
			t.Fatalf("phase %q decoded as %d, %v", text, phase, err)
		}
		data, err := json.Marshal(report{Phase: tc.phase})
		if err != nil || string(data) != `{"phase":"`+tc.name+`"}` {
			t.Fatalf("phase %q changed on the wire: %s, %v", tc.name, data, err)
		}
		var replay report
		if err = json.Unmarshal(data, &replay); err != nil || replay.Phase != tc.phase {
			t.Fatalf("replay of %s returned phase %d, %v", data, replay.Phase, err)
		}
	}
}

func TestExecutionPhaseRejectsInvalidEvidence(t *testing.T) {
	t.Parallel()
	for _, phase := range []public.ExecutionPhase{public.ExecutionPhaseUnspecified, 255} {
		if _, err := phase.MarshalText(); err == nil || phase.String() != "" {
			t.Errorf("invalid phase %d has a text representation", phase)
		}
		if _, err := json.Marshal(phase); err == nil {
			t.Errorf("encoded invalid phase %d as JSON", phase)
		}
	}
	for _, name := range []string{"", "unspecified", "lost", "unknown", "completed", "stopped", "RUNNING", "running ", "start-unconfirmed", "3"} {
		phase := public.ExecutionPhaseRunning
		if err := phase.UnmarshalText([]byte(name)); err == nil || phase != public.ExecutionPhaseRunning {
			t.Errorf("invalid text %q returned phase %d, %v", name, phase, err)
		}
	}
	for _, raw := range []string{`null`, `0`, `3`, `255`, `true`, `[]`, `{}`, `""`, `"lost"`, `"unknown"`, `"FINISHED"`, `"3"`} {
		phase := public.ExecutionPhaseRunning
		if err := json.Unmarshal([]byte(raw), &phase); err == nil || phase != public.ExecutionPhaseRunning {
			t.Errorf("invalid JSON %s returned phase %d, %v", raw, phase, err)
		}
	}
}
