package integration_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestCommandOptionsStayOutOfStorage(t *testing.T) {
	for name, spawnErr := range map[string]error{"confirmed": nil, "reply lost": errors.New("reply unavailable")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
			in := process.LaunchInput{
				TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(),
				Script: "private-script --password=private-password",
				Dir:    "private-directory", Directories: []string{"private-parent"}, Env: map[string]string{"VAR_PRIVATE": "private-value"},
			}
			ctx := t.Context()
			p.daemon.spawnErr = spawnErr
			got, err := p.svc.Launch(tenantMember(ctx, p.tenantID), in)
			if spawnErr != nil {
				_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
			} else if err != nil {
				t.Fatal(err)
			}
			if got.ID != in.ExecutionID || !got.SpawnMayHaveBeenSent || len(p.daemon.spawns) != 1 {
				t.Fatalf("execution = %+v, sends = %d", got, len(p.daemon.spawns))
			}
			req := p.daemon.spawns[0]
			if req.ExecutionID != in.ExecutionID || req.BootSequence != p.daemon.bootSequence || req.Dir != in.Dir || !slices.Equal(req.Directories, in.Directories) || !maps.Equal(req.Env, in.Env) || req.Script != in.Script {
				t.Fatal("command options changed during delivery")
			}
			rc, rcErr := p.redis.Raw(ctx)
			if rcErr != nil {
				t.Fatal(rcErr)
			}
			fields, hErr := rc.Do(ctx, rc.B().Hgetall().Key(testRecKey(p.redis, p.tenantID, p.ID, in.ExecutionID)).Build()).AsStrMap()
			if hErr != nil || len(fields) == 0 {
				t.Fatalf("HGETALL = (%v, %v)", fields, hErr)
			}
			for _, value := range []string{"private-script", "private-password", in.Dir, in.Directories[0], "VAR_PRIVATE", "private-value"} {
				for k, v := range fields {
					if strings.Contains(k, value) || strings.Contains(v, value) {
						t.Fatalf("Redis record exposed command option %q in field %q", value, k)
					}
				}
				if err != nil && strings.Contains(err.Error(), value) {
					t.Fatal("response exposed command options")
				}
			}
			p.daemon.spawnErr = nil

			repeated, err := p.svc.GetExecutionRecord(ctx, process.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: in.ExecutionID})
			if err != nil || !repeated.SameAttempt(got) || len(p.daemon.spawns) != 1 || p.daemon.bootCalls != 1 {
				t.Fatalf("duplicate changed the command: %+v, %v", repeated, err)
			}
			p.requireNoJobs(t)
		})
	}
}

func (f fixture) requireNoJobs(t *testing.T) {
	t.Helper()
	var n int
	if err := f.db.OpenSuperuser(t).QueryRow(t.Context(), `SELECT count(*) FROM public.river_job`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("queued jobs = %d, want 0, err = %v", n, err)
	}
}

func TestCommandOptionsRejectInvalidInputBeforeStorage(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "true"}
	for _, env := range []map[string]string{{"": "private-value"}, {"A=B": "private-value"}, {"VAR": "private-value\x00"}, {"VAR": "private-value\xff"}, {"memohd_token": "private-value"}, {"MEMOHD_LAUNCH": "private-value"}, {"Path": "a", "PATH": "b"}} {
		in.Env = env
		_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), in)
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
		if strings.Contains(err.Error(), "private-value") {
			t.Fatal("invalid input exposed")
		}
	}
	in.Env = nil
	in.Dir = "private-dir\x00"
	_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), in)
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	p.requireNoJobs(t)
	if strings.Contains(err.Error(), "private-dir") || len(p.daemon.spawns) != 0 || p.daemon.bootCalls != 0 {
		t.Fatal("invalid command disclosed, persisted or dispatched")
	}
}

func TestInvalidScriptsNeverRegisterOrDispatchAProcess(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse))
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"", "   ", "private\x00", "private\xff"} {
		proc, startErr := ws.Command(script).Spawn(ctx)
		if proc != nil || !errors.Is(startErr, public.ErrStartFailed) || strings.Contains(startErr.Error(), "private") {
			t.Errorf("invalid script %q was accepted or disclosed: %v", script, startErr)
		}
	}
	if p.daemon.bootCalls != 0 || len(p.daemon.spawns) != 0 {
		t.Fatalf("invalid command: %d lookups, %d spawns", p.daemon.bootCalls, len(p.daemon.spawns))
	}
}

func TestCommandOptionsDoNotReplayOnAnotherBoot(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	p.daemon.spawnErr = errors.New("lost reply")
	in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "sh", Dir: "first", Env: map[string]string{"PATH": "/bin"}}
	_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), in)
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	p.daemon.bootSequence = p.connectRun(t, "second").StartSequence
	p.daemon.spawnErr = nil
	if _, err = p.svc.GetExecutionRecord(t.Context(), process.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: in.ExecutionID}); err != nil {
		t.Fatal(err)
	}
	p.requireNoJobs(t)
	if len(p.daemon.spawns) != 1 || p.daemon.spawns[0].BootSequence == p.daemon.bootSequence {
		t.Fatal("a command that may have started was repeated on a new boot")
	}
}
