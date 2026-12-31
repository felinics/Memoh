package schedule_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/schedule"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type fakeScheduleServer struct {
	agentsessionv1connect.UnimplementedAgentScheduleServiceHandler
	listCalls  int
	lastChange *pb.ChangeScheduleRequest
}

func (s *fakeScheduleServer) ListSchedules(_ context.Context, req *pb.ListSchedulesRequest) (*pb.ListSchedulesResponse, error) {
	s.listCalls++
	if req.GetPageToken() == "p2" {
		return &pb.ListSchedulesResponse{Items: []*pb.ConversationSchedule{{ScheduleId: "sched-2"}}}, nil
	}
	return &pb.ListSchedulesResponse{
		Items:         []*pb.ConversationSchedule{{ScheduleId: "sched-1"}},
		NextPageToken: "p2",
	}, nil
}

func (s *fakeScheduleServer) ChangeSchedule(_ context.Context, req *pb.ChangeScheduleRequest) (*pb.ChangeScheduleResponse, error) {
	s.lastChange = req
	return &pb.ChangeScheduleResponse{Schedule: &pb.ConversationSchedule{ConversationId: req.GetConversationId()}}, nil
}

func TestScheduleSessionSynonymListAllAndFiveFieldUTCCron(t *testing.T) {
	t.Parallel()
	svc := &fakeScheduleServer{}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentScheduleServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	convID := uuid.NewV7().String()
	schedID := uuid.NewV7().String()

	run := func(args ...string) (int, string) {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(schedule.NewCommand(rt))
		if err := clikit.Validate(app); err != nil {
			t.Fatalf("clikit.Validate: %v", err)
		}
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		full := slices.Concat([]string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1"}, args)
		code := app.Run(t.Context(), full)
		return code, diag.String()
	}

	// 1. schedule list --all follows pagination cleanly.
	if code, diag := run("schedule", "list", "--all", "--json"); code != clikit.ExitOK {
		t.Fatalf("schedule list --all exit=%d stderr=%s", code, diag)
	}
	if svc.listCalls != 2 {
		t.Fatalf("schedule list --all calls = %d, want 2", svc.listCalls)
	}

	// 2. 5-field bare UTC cron normalizes to CRON_TZ=UTC, and --session works as synonym for --agent.
	if code, diag := run("schedule", "create", "--session", convID, "--description", "daily", "--message", "ping", "--cron", "0 9 * * 1-5"); code != clikit.ExitOK {
		t.Fatalf("schedule create 5-field cron exit=%d stderr=%s", code, diag)
	}
	if svc.lastChange.GetConversationId() != convID || svc.lastChange.GetCreate().GetTrigger().GetCron() != "CRON_TZ=UTC 0 9 * * 1-5" {
		t.Fatalf("unexpected create change: %+v", svc.lastChange)
	}

	// 3. Existing CRON_TZ=<zone> syntax is preserved verbatim on update.
	if code, diag := run("schedule", "update", schedID, "--session", convID, "--cron", "CRON_TZ=Asia/Shanghai 30 8 * * *"); code != clikit.ExitOK {
		t.Fatalf("schedule update zoned cron exit=%d stderr=%s", code, diag)
	}
	if svc.lastChange.GetConversationId() != convID || svc.lastChange.GetUpdate().GetTrigger().GetCron() != "CRON_TZ=Asia/Shanghai 30 8 * * *" {
		t.Fatalf("unexpected update change: %+v", svc.lastChange)
	}

	// 4. schedule delete accepts --session.
	if code, diag := run("schedule", "delete", schedID, "--session", convID); code != clikit.ExitOK {
		t.Fatalf("schedule delete --session exit=%d stderr=%s", code, diag)
	}
	if svc.lastChange.GetConversationId() != convID || svc.lastChange.GetDeleteScheduleId() != schedID {
		t.Fatalf("unexpected delete change: %+v", svc.lastChange)
	}

	// 5. Reject conflicting --agent + --session, missing target, and invalid cron shapes.
	for _, bad := range [][]string{
		{"schedule", "create", "--agent", convID, "--session", convID, "--description", "d", "--message", "m", "--delay-seconds", "60"},
		{"schedule", "create", "--description", "d", "--message", "m", "--delay-seconds", "60"},
		{"schedule", "create", "--session", convID, "--description", "d", "--message", "m", "--cron", "0 9 * *"},
		{"schedule", "create", "--session", convID, "--description", "d", "--message", "m", "--cron", "CRON_TZ= 0 9 * * *"},
		{"schedule", "create", "--session", convID, "--description", "d", "--message", "m", "--cron", "CRON_TZ=UTC 0 9 * *"},
		{"schedule", "create", "--session", convID, "--description", "d", "--message", "m", "--cron", "0 9 * * * *"},
		{"schedule", "delete", schedID, "--agent", convID, "--session", convID},
	} {
		if code, _ := run(bad...); code != clikit.ExitUsage {
			t.Errorf("invalid %v exit=%d, want %d", bad, code, clikit.ExitUsage)
		}
	}
}
