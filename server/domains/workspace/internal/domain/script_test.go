package domain

import (
	"maps"
	"testing"
)

func TestValidateScriptNameAndApplyDerivedScript(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{"pgsql", "git-apply", "my_script.v2", "A1"} {
		got, err := ValidateScriptName(" " + valid + " ")
		if err != nil || got != valid {
			t.Fatalf("ValidateScriptName(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
		}
	}
	for _, bad := range []string{"", "   ", "-leading-dash", "has space", "bad/slash", "bad,comma"} {
		if _, err := ValidateScriptName(bad); err == nil {
			t.Fatalf("ValidateScriptName(%q) unexpectedly succeeded", bad)
		}
	}

	custom := WorkspaceScript{
		Name:         "pgsql",
		BaseExecutor: "python",
		Script:       "import os\nsql = os.environ.pop('MEMOH_CMD')\nprint(sql)",
	}
	userScript := "SELECT count(*) FROM orders;"
	userEnv := map[string]string{
		"PGHOST":    "127.0.0.1",
		"memoh_cmd": "stale-value",
	}

	base, body, env := ApplyDerivedScript(custom, userScript, userEnv)
	if base != "python" {
		t.Fatalf("base = %q, want python", base)
	}
	if body != custom.Script {
		t.Fatalf("script body mismatch: got %q", body)
	}
	wantEnv := map[string]string{
		"PGHOST":     "127.0.0.1",
		DeriveEnvVar: userScript,
	}
	if !maps.Equal(env, wantEnv) {
		t.Fatalf("env = %v, want %v", env, wantEnv)
	}
	// Ensure caller map was not mutated.
	if userEnv["memoh_cmd"] != "stale-value" || userEnv[DeriveEnvVar] != "" {
		t.Fatalf("ApplyDerivedScript mutated caller env: %v", userEnv)
	}
}
