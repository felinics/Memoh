package memohcli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

type controlServer struct {
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	received chan *pb.SubmitControlRequest
}

func (s controlServer) SubmitControl(_ context.Context, req *pb.SubmitControlRequest) (*pb.SubmitControlResponse, error) {
	s.received <- req
	return &pb.SubmitControlResponse{ConversationId: req.GetConversationId(), MessageId: req.GetMessageId()}, nil
}

func TestMemberCommandPreservesIntent(t *testing.T) {
	t.Parallel()
	server := controlServer{received: make(chan *pb.SubmitControlRequest, 1)}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentChatServiceHandler(cs, server)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	base := []string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1", "agent"}
	target := []string{"--agent", uuid.NewV7().String(), "--expected-turn-clock", "3"}
	for _, command := range []string{"config set --model m", "compact"} {
		for flag, want := range map[string]*bool{"": nil, "--resume=true": new(true), "--resume=false": new(false)} {
			app := memohcli.NewApp()
			var diag bytes.Buffer
			app.Stdout, app.Stderr = &bytes.Buffer{}, &diag
			app.Getenv = func(key string) string {
				if key == "XDG_CONFIG_HOME" {
					return dir
				}
				return ""
			}
			args := slices.Concat(base, strings.Fields(command), target, strings.Fields(flag))
			if code := app.Run(t.Context(), args); code != 0 {
				t.Fatalf("%s %s: exit %d, %s", command, flag, code, &diag)
			}
			req := <-server.received
			var resume *bool
			switch action := req.GetAction().(type) {
			case *pb.SubmitControlRequest_Config:
				resume = action.Config.Resume
			case *pb.SubmitControlRequest_Compact:
				resume = action.Compact.Resume
			default:
				t.Fatalf("%s sent %T", command, action)
			}
			if !reflect.DeepEqual(resume, want) {
				t.Errorf("%s %s sent resume=%v", command, flag, resume)
			}
		}
	}
}
