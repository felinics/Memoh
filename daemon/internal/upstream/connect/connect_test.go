//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
)

func TestDialerRequiresTerminalProtocolVersion(t *testing.T) {
	t.Parallel()
	for _, version := range []linkv1.ProtocolVersion{-1, 0, 1, 2, 3, 4, 5, 6, 7, peerVersion, 9, 99} {
		t.Run(version.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer, dialer := startPTYPeer(ctx, t, version)
			identity, identifyErr := dialer.Identify(ctx)
			conn, dialErr := dialer.Dial(ctx, "instance")
			if conn != nil {
				defer func() { _ = conn.Close() }()
			}
			if version != peerVersion {
				if !errors.Is(identifyErr, upstream.ErrIncompatible) || identity != (upstream.Identity{}) {
					t.Errorf("Identify = %+v, %v, want ErrIncompatible", identity, identifyErr)
				}
				if !errors.Is(dialErr, upstream.ErrIncompatible) || conn != nil {
					t.Errorf("Dial = (%v, %v), want nil and ErrIncompatible", conn, dialErr)
				}
				return
			}
			if identifyErr != nil || identity.WorkspaceID != peer.identity.GetWorkspaceId() {
				t.Fatalf("Identify = %+v, %v", identity, identifyErr)
			}
			if dialErr != nil || conn == nil || conn.Identity() != identity || conn.StartSeq() != ptyBoot {
				t.Fatalf("Dial = %v", dialErr)
			}
		})
	}
}

func TestDialerRejectsInvalidIdentityAndUnadvertisedCapabilities(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*ptyPeer){
		"incomplete identity":  func(p *ptyPeer) { p.identity.TenantId = "" },
		"wrong workspace":      func(p *ptyPeer) { p.identity.WorkspaceId = "other" },
		"extra capability":     func(p *ptyPeer) { p.capabilities = []string{"unknown"} },
		"old files capability": func(p *ptyPeer) { p.capabilities = []string{"files_v2"} },
		"duplicate files":      func(p *ptyPeer) { p.capabilities = []string{"files_v3", "files_v3"} },
		"old cli capability":   func(p *ptyPeer) { p.capabilities = []string{"cli_v2"} },
		"wrong case":           func(p *ptyPeer) { p.capabilities = []string{"PTY"} },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newPTYPeer(ctx, peerVersion)
			change(peer)
			identity, err := peer.start(t).Identify(ctx)
			if !errors.Is(err, upstream.ErrIncompatible) || identity != (upstream.Identity{}) {
				t.Fatalf("Identify = %+v, %v, want ErrIncompatible", identity, err)
			}
		})
	}
}

func TestDialerRejectsWelcomeThatChangesSelection(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*linkv1.Welcome){
		"installation":         func(w *linkv1.Welcome) { w.GetIdentity().InstallationId = "other" },
		"tenant":               func(w *linkv1.Welcome) { w.GetIdentity().TenantId = "other" },
		"workspace":            func(w *linkv1.Welcome) { w.GetIdentity().WorkspaceId = "other" },
		"missing identity":     func(w *linkv1.Welcome) { w.Identity = nil },
		"missing epoch":        func(w *linkv1.Welcome) { w.Epoch = 0 },
		"downgrade":            func(w *linkv1.Welcome) { w.ProtocolVersion = 7 },
		"extra capability":     func(w *linkv1.Welcome) { w.Capabilities = []string{"unknown"} },
		"old files capability": func(w *linkv1.Welcome) { w.Capabilities = []string{"pty", "files_v2"} },
		"duplicate files":      func(w *linkv1.Welcome) { w.Capabilities = []string{"files_v3", "files_v3"} },
		"duplicate":            func(w *linkv1.Welcome) { w.Capabilities = []string{"pty", "pty"} },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newPTYPeer(ctx, peerVersion)
			change(peer.welcome)
			dialer := peer.start(t)
			if _, err := dialer.Identify(ctx); err != nil {
				t.Fatal(err)
			}
			conn, err := dialer.Dial(ctx, "instance")
			if conn != nil {
				_ = conn.Close()
				t.Fatal("accepted inconsistent Welcome")
			}
			if !errors.Is(err, upstream.ErrIncompatible) {
				t.Fatalf("Dial = %v, want ErrIncompatible", err)
			}
		})
	}
}

func TestFileRequestsRequireNegotiation(t *testing.T) {
	t.Parallel()
	for name, selected := range map[string][]string{
		"files only": {"files_v3"},
		"both":       {"pty", "files_v3"},
		"pty only":   {"pty"},
		"neither":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newPTYPeer(ctx, peerVersion)
			peer.capabilities, peer.welcome.Capabilities = selected, selected
			dialer := peer.start(t)
			if _, err := dialer.Identify(ctx); err != nil {
				t.Fatal(err)
			}
			conn, err := dialer.Dial(ctx, "instance")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
				t.Fatal(err)
			}
			select {
			case link := <-peer.ready:
				req := &linkv1.FileSystemRequest{Id: "request", Operation: &linkv1.FileSystemRequest_Stat{Stat: &linkv1.FileStat{Path: "file"}}}
				if err = link.stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_FileRequest{FileRequest: req}}); err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			cmd, err := conn.Recv(ctx)
			if slices.Contains(selected, "files_v3") {
				if err != nil || cmd.ID != "request" || cmd.File == nil || cmd.File.Path != "file" {
					t.Fatalf("file request not delivered: %+v, %v", cmd, err)
				}
			} else if !errors.Is(err, upstream.ErrClosed) || cmd.File != nil {
				t.Fatalf("unnegotiated file request: %+v, %v", cmd, err)
			}
		})
	}
}

func TestEchoCommandRunsEndToEndOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dialer := srv.NewDialer()
	dialer.SetHeartbeat(50*time.Millisecond, time.Second)

	stateDir := t.TempDir()
	st, err := store.Open(stateDir, "")
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close daemon store: %v", closeErr)
		}
	})
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, FileRoot: t.TempDir(), StateDir: stateDir, WorkspaceID: srv.WorkspaceID,
		RedialDelay: 20 * time.Millisecond,
	})
	go func() { done <- d.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("daemon Run: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})

	srv.AwaitRoute(t, srv.WorkspaceID)
	executionID := newExecutionID()
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, spawnCommand(executionID, "printf hi", nil))
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("spawn reply = (%+v, %v), want OK", reply, err)
	}

	ev := srv.WaitResult(t, executionID)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.ExitCode == nil || ev.GetExitCode() != 0 {
		t.Fatalf("execution result = %+v, want exit 0", ev)
	}
	if ev.StdoutOffset == nil || ev.GetStdoutOffset() != 2 {
		t.Fatalf("final stdout offset = %v, want 2", ev.StdoutOffset)
	}

	readReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, readOutputCommand(executionID, 1024))
	if err != nil || !hasRange(readReply) || string(readReply.GetRange().GetData()) != "hi" || readReply.GetRange().GetOffset() != 0 || !readReply.GetRange().GetEof() {
		t.Fatalf("read output reply = (%+v, %v), want hi EOF at offset 0", readReply, err)
	}
}

func TestDaemonRefusesDowngradeBeforeBinding(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	peer := newPTYPeer(ctx, 7)
	dir := t.TempDir()
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	dialer := upstreamconnect.NewDialer(connect.NewClient(connectinprocess.New(rpc)), ptyWorkspaceID)
	d := daemon.New(daemon.Config{Store: st, Dialer: dialer, FileRoot: t.TempDir(), StateDir: dir, WorkspaceID: ptyWorkspaceID})
	if err = d.Run(ctx); !errors.Is(err, upstream.ErrIncompatible) {
		t.Fatalf("daemon returned %v, want ErrIncompatible", err)
	}
	if _, bound := st.Identity(); bound {
		t.Fatal("incompatible server bound the state directory")
	}
}

func TestDaemonWithInvalidFileRootNeverAdvertisesFilesOrCallsIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fileRoot func(stateDir string) string
	}{
		{name: "empty", fileRoot: func(string) string { return "" }},
		{name: "missing", fileRoot: func(string) string { return filepath.Join(t.TempDir(), "missing") }},
		{name: "overlapping state dir", fileRoot: func(stateDir string) string { return stateDir }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer := newPTYPeer(ctx, peerVersion)
			stateDir := t.TempDir()
			st, err := store.Open(stateDir, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			rpc := connect.NewServer()
			linkv1connect.RegisterLinkServiceHandler(rpc, peer)
			dialer := upstreamconnect.NewDialer(connect.NewClient(connectinprocess.New(rpc)), ptyWorkspaceID)
			var localReady atomic.Int32
			d := daemon.New(daemon.Config{
				Store:        st,
				Dialer:       dialer,
				FileRoot:     tc.fileRoot(stateDir),
				StateDir:     stateDir,
				WorkspaceID:  ptyWorkspaceID,
				OnLocalReady: func() { localReady.Add(1) },
			})
			if err = d.Run(ctx); err == nil {
				t.Fatal("daemon started without a valid file root")
			}
			if localReady.Load() != 0 {
				t.Fatalf("OnLocalReady called %d times, want 0", localReady.Load())
			}
			if peer.identifyCalls.Load() != 0 || peer.connectCalls.Load() != 0 {
				t.Fatalf("dialer contacted server before project root opened: identify=%d connect=%d", peer.identifyCalls.Load(), peer.connectCalls.Load())
			}
			if _, bound := st.Identity(); bound {
				t.Fatal("state directory bound despite invalid file root")
			}
		})
	}
}
