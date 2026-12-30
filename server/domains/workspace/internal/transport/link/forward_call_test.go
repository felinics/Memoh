package link

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestHolderAcceptsFastSenderWithoutExtendingReplayWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w callWindow
		id := uuid.NewV7()
		sender := time.Now().Add(10 * time.Millisecond)
		expires := callDeadline(t.Context(), sender).UnixMilli()
		time.Sleep(2 * time.Millisecond)
		if !w.take(id, expires) || w.take(id, expires) {
			t.Fatal("expected one delivery with a fast sender")
		}
		if w.take(uuid.NewV7(), time.Now().Add(15*time.Second).UnixMilli()+1) {
			t.Fatal("holder accepted more than 15 seconds of validity")
		}
		end := sender.Add(time.Second)
		ctx, cancel := context.WithDeadline(t.Context(), end)
		defer cancel()
		if !callDeadline(ctx, sender).Equal(end) {
			t.Fatal("changed an earlier caller deadline")
		}
		time.Sleep(time.Until(time.UnixMilli(expires)))
		if w.take(uuid.NewV7(), expires) || w.take(id, expires) {
			t.Fatal("accepted an expired request")
		}
	})
}

func TestHolderRequiresMatchingProcessBoot(t *testing.T) {
	t.Parallel()
	for _, p := range []holderPayload{
		holderInput{WriteID: uuid.NewV7(), Data: []byte("x")},
		holderKill{},
		holderOutput{Offset: 0, Limit: 8},
	} {
		call := holderCall{Payload: p, Execution: domain.NewExecutionID(), ProcessBoot: 2, Access: clientExecutionAccess(uuid.NewV7(), 0)}
		if _, input := p.(holderInput); input {
			if call.valid(2) {
				t.Fatal("input without an actor type was accepted")
			}
			call.ActorType = "customer"
		}
		if !call.valid(2) || call.valid(1) || call.valid(3) {
			t.Errorf("incorrect process boot check for %s", p.replyScope())
		}
		member := call.Access.Scope.MemberID
		call.Access.Scope.MemberID = uuid.NewV7()
		if call.valid(2) {
			t.Errorf("mismatched session member authorized %s", p.replyScope())
		}
		call.Access.Scope.MemberID = member
		call.ProcessBoot = 0
		if call.valid(2) {
			t.Errorf("missing process boot accepted for %s", p.replyScope())
		}
	}
}

func TestAgentInputCarriesOnlyTheClaimedWrite(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		access := clientExecutionAccess(c.entry.TenantID, 3)
		req := process.WriteRequest{
			TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID, CredentialID: c.entry.CredentialID,
			AccessRevision: access.Revision, ExecutionID: domain.NewExecutionID(), BootSequence: c.entry.Assignment.StartSequence,
			WriteID: uuid.NewV7(), Data: []byte("unchanged"),
		}.WithClientAccess(ctx, access)
		c.authorize = func(_ context.Context, op *operation, _ bool) error {
			if op.err != nil || op.access != access || op.actorType != string(authctx.PlaneCustomer) || op.route != c.entry.Route() {
				return shared.Forbidden()
			}
			return nil
		}
		cmd, err := answerCommand(t, c, commands, statusReply(linkv1.ReplyStatus_REPLY_STATUS_OK), func() error {
			got, writeErr := c.WriteStdin(ctx, req)
			if got != domain.WriteOK {
				t.Errorf("write outcome = %q, %v", got, writeErr)
			}
			return writeErr
		})
		if err != nil || cmd.GetWriteStdin().GetWriteId() != req.WriteID.String() || !bytes.Equal(cmd.GetWriteStdin().GetData(), req.Data) {
			t.Fatalf("claimed input not sent verbatim: %v", err)
		}
		forwarder := Forwarder{Base: &shared.Base{}}
		route := shared.Route{Holder: uuid.NewV7(), Credential: req.CredentialID, Start: req.BootSequence + 1, Epoch: 1}
		if _, err = forwarder.WriteStdin(ctx, route, req); !errors.Is(err, process.ErrBootChanged) {
			t.Fatalf("agent input failed to check the original boot: %v", err)
		}
		changed := req
		changed.WriteID = uuid.NewV7()
		if _, err = c.WriteStdin(ctx, changed); err == nil {
			t.Fatal("changed dispatch reused a grant")
		}
		req.Data[0]++
		if _, ok := req.ClientAccess(); ok {
			t.Fatal("changed data reused a grant")
		}
		req.Data[0]--
		cancel()
		if _, ok := req.ClientAccess(); ok || len(commands) != 0 {
			t.Fatal("input grant survived its request or replayed input")
		}
	})
}

func TestHolderRejectsInputOutsideOriginalInitiator(t *testing.T) {
	t.Parallel()
	execution := domain.Execution{
		TenantID: uuid.NewV7(), ID: domain.NewExecutionID(), BootSequence: 1,
		Initiator: uuid.NewV7(), InitiatorType: "customer",
	}
	access := shared.ForwardAccess{Tenant: execution.TenantID, Principal: execution.Initiator, Scope: domain.Caller{MemberID: execution.Initiator, Session: true}}
	write := holderCall{
		Payload:   holderInput{WriteID: uuid.NewV7(), Data: []byte("input")},
		Access:    access,
		ActorType: execution.InitiatorType,
		Execution: execution.ID, ProcessBoot: 1,
	}
	c := &serverConn{caps: connections.Capabilities{SupportsExec: true, SupportsPTY: true}}
	for name, target := range map[string]domain.Execution{
		"another member": {ID: execution.ID, BootSequence: 1, Initiator: uuid.NewV7(), InitiatorType: execution.InitiatorType},
		"wrong type":     {ID: execution.ID, BootSequence: 1, Initiator: execution.Initiator, InitiatorType: "machine"},
	} {
		reply, err := c.executeForward(t.Context(), target, write, shared.Route{})
		reply.setStatus(err)
		if reply.Status != "not_found" {
			t.Errorf("%s: got %s, want not_found", name, reply.Status)
		}
	}
	write.ActorType = ""
	reply, err := c.executeForward(t.Context(), execution, write, shared.Route{})
	reply.setStatus(err)
	if reply.Status != "not_found" {
		t.Errorf("missing actor type: got %s, want not_found", reply.Status)
	}
}

func TestQueuedMachineWritesRequireCurrentAssignment(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		c.authorize = c.checkOperation
		c.service.Routes = routing.Table{}
		c.service.connections = connection.New(shared.New(shared.Deps{}), nil)
		c.caps.SupportsFiles = true
		c.calling <- struct{}{}
		inputDone, fileDone := make(chan error, 1), make(chan error, 1)
		go func() {
			ctx := authctx.WithContext(t.Context(), authctx.AuthContext{
				Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
				ActorID: uuid.NewV7(), TenantID: c.entry.TenantID, Permissions: []authctx.Permission{public.PermUse},
			})
			_, err := c.WriteStdin(ctx, process.WriteRequest{
				TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID,
				ExecutionID: domain.NewExecutionID(), CredentialID: c.entry.CredentialID, BootSequence: c.entry.Assignment.StartSequence,
				WriteID: uuid.NewV7(), Data: []byte("x"),
			})
			inputDone <- err
		}()
		go func() {
			_, err := c.executeForward(t.Context(), domain.Execution{}, holderCall{
				Payload: holderFile{Request: files.Request{Action: files.Write, Path: "target", Data: []byte("content")}},
			}, c.entry.Route())
			fileDone <- err
		}()
		synctest.Wait()
		if len(c.pending) != 1 || len(c.filePending) != 1 {
			t.Errorf("expected both calls to queue, got %d commands and %d files", len(c.pending), len(c.filePending))
		}
		<-c.calling
		synctest.Wait()
		if len(commands) != 0 || len(c.pending) != 0 || len(c.filePending) != 0 || c.Closed() {
			t.Fatal("unverified assignment sent a command, leaked a waiter or closed the link")
		}
		if err := <-inputDone; !errors.Is(err, connections.ErrNotSent) || !errors.Is(err, process.ErrNotConnected) {
			t.Errorf("unverified input: %v", err)
		}
		if err := <-fileDone; !errors.Is(err, public.ErrWorkspaceOffline) || errors.Is(err, public.ErrOutcomeUnknown) {
			t.Errorf("unverified file mutation: %v", err)
		}
	})
}

func TestHolderDistinguishesUnsentFileWriteFromLostReply(t *testing.T) {
	t.Parallel()
	c := &serverConn{
		caps: connections.Capabilities{SupportsFiles: true}, done: make(chan struct{}), fileSlots: make(chan struct{}, 1),
		filePending: make(map[string]chan *linkv1.FileSystemReply),
	}
	c.Close(connections.CloseUnspecified)
	call := holderCall{Payload: holderFile{Request: files.Request{Action: files.Write, Path: "target", Data: []byte("content")}}}
	reply, err := c.executeForward(t.Context(), domain.Execution{}, call, shared.Route{})
	if !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatalf("closed before transport write: %v", err)
	}
	reply.setStatus(err)
	if got := reply.result(); !errors.Is(got, process.ErrNotConnected) || errors.Is(got, public.ErrOutcomeUnknown) {
		t.Fatalf("unsent write returned %v", got)
	}
	reply.setStatus(errors.Join(public.ErrOutcomeUnknown, public.ErrWorkspaceOffline))
	if got := reply.result(); !errors.Is(got, public.ErrOutcomeUnknown) || errors.Is(got, process.ErrNotConnected) {
		t.Fatalf("unconfirmed write returned %v", got)
	}
}

func TestHolderCallWindowRejectsConcurrentAndExpiredDeliveries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w callWindow
		id := uuid.NewV7()
		expires := time.Now().Add(callLifetime).UnixMilli()
		var sent atomic.Int32
		var group sync.WaitGroup
		for range 64 {
			group.Go(func() {
				if w.take(id, expires) {
					sent.Add(1)
				}
			})
		}
		group.Wait()
		if sent.Load() != 1 || w.take(uuid.NewV7(), expires+1) {
			t.Fatal("duplicate or overlong request admitted")
		}
		for range maxLiveCalls - 1 {
			if !w.take(uuid.NewV7(), expires) {
				t.Fatal("early refusal")
			}
		}
		if w.take(uuid.NewV7(), expires) || w.take(id, expires) {
			t.Fatal("evicted a live ID")
		}
		time.Sleep(callLifetime)
		if w.take(id, expires) || !w.take(uuid.NewV7(), time.Now().Add(time.Second).UnixMilli()) || w.take(id, expires) {
			t.Fatal("expired request accepted or expired IDs not released")
		}
	})
}

func TestHolderSealsBindPayloadAndReplyToOneConnection(t *testing.T) {
	t.Parallel()
	keys, err := crypto.NewKeyringFromSecret("test", rand.Text()+rand.Text(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2}
	binding := callBinding(workspace, route)
	path, data := rand.Text(), []byte(rand.Text())
	call := holderCall{ID: uuid.NewV7(), Access: clientExecutionAccess(tenant, 0), Payload: holderFile{Request: files.Request{Action: files.Write, Path: path, Data: data}}}
	raw, err := sealCall(keys, call, workspace, route)
	wire, marshalErr := proto.Marshal(raw)
	if err != nil || marshalErr != nil || raw.GetCiphertext() == "" || bytes.Contains(wire, data) || bytes.Contains(wire, []byte(path)) {
		t.Fatal("plaintext file request", err)
	}
	decoded, err := openCall(keys, raw, workspace, route)
	file, ok := decoded.Payload.(holderFile)
	if err != nil || !ok || !decoded.valid(route.Start) || !bytes.Equal(file.Request.Data, data) || file.Request.Path != path || decoded.Access.Principal != call.Access.Principal {
		t.Fatal("lost operation identity", err)
	}
	decoded.Access.Revision++
	if decoded.valid(route.Start) {
		t.Fatal("different access revision authorized a file write")
	}
	for _, change := range []func(*shared.Route){
		func(r *shared.Route) { r.Holder = uuid.NewV7() }, func(r *shared.Route) { r.Credential = domain.NewCredentialID() }, func(r *shared.Route) { r.Start++ }, func(r *shared.Route) { r.Epoch++ },
	} {
		other := route
		change(&other)
		if _, err = openCall(keys, raw, workspace, other); err == nil {
			t.Fatal("accepted a different connection")
		}
	}
	if _, err = openCall(keys, raw, public.NewWorkspaceID(), route); err == nil {
		t.Fatal("accepted a different workspace")
	}
	reply := holderReply{}
	reply.File.Revision = string(data)
	reply.setStatus(public.ErrRevisionConflict)
	if reply.File.Revision != "" {
		t.Fatal("conflict retained a file revision")
	}
	sealed, err := sealReply(keys, call, reply, binding)
	wire, marshalErr = proto.Marshal(sealed)
	if err != nil || marshalErr != nil || sealed.GetCiphertext() == "" || bytes.Contains(wire, data) {
		t.Fatal("plaintext conflict reply", err)
	}
	other := call
	other.ID = uuid.NewV7()
	if _, err = openReply(keys, other, sealed, binding); err == nil {
		t.Fatal("reply was accepted by another request")
	}
	got, err := openReply(keys, call, sealed, binding)
	if err != nil || !errors.Is(got.result(), public.ErrRevisionConflict) || got.File.Revision != "" {
		t.Fatal("changed conflict classification or returned a revision", err)
	}
	call.ID = uuid.NewV7()
	call.Payload = holderFile{Request: files.Request{Action: files.Read, Path: path, Limit: 128}}
	reply = holderReply{Status: "ok"}
	reply.File.Data, reply.File.Info.Size, reply.File.Revision = data, int64(len(data)), rand.Text()
	sealed, err = sealReply(keys, call, reply, binding)
	wire, marshalErr = proto.Marshal(sealed)
	if err != nil || marshalErr != nil || sealed.GetCiphertext() == "" || bytes.Contains(wire, data) || bytes.Contains(wire, []byte(reply.File.Revision)) {
		t.Fatal("plaintext range reply", err, marshalErr)
	}
	got, err = openReply(keys, call, sealed, binding)
	if err != nil || got.result() != nil || !bytes.Equal(got.File.Data, data) || got.File.Revision != reply.File.Revision {
		t.Fatal("changed sealed range reply", err)
	}
}

func TestHolderAllowsPostReplyInputAfterExitButRejectsRevocation(t *testing.T) {
	t.Parallel()
	initiator := uuid.NewV7()
	now := time.Now().UTC()
	input := holderInput{WriteID: uuid.NewV7(), Data: []byte("go\n")}
	call := holderCall{
		Payload:   input,
		ActorType: string(authctx.PlaneCustomer),
		Access: shared.ForwardAccess{
			Tenant: uuid.NewV7(), Principal: initiator,
			Scope: domain.Caller{MemberID: initiator, Session: true},
		},
	}
	finished := domain.Execution{
		TenantID: call.Access.Tenant, ID: domain.NewExecutionID(), BootSequence: 1,
		Initiator: initiator, InitiatorType: call.ActorType,
		Result: &domain.ExecutionResult{Result: domain.ResultExit, FinishedAt: now},
	}
	if call.allowsWrite(finished, process.WriteRequest(input), true) {
		t.Fatal("pre-send check allowed input after execution finished")
	}
	if !call.allowsWrite(finished, process.WriteRequest(input), false) || !call.canReceive(finished) {
		t.Fatal("post-reply check rejected confirmed input after execution exited")
	}
	revoked := finished
	revoked.AccessRevokedAt = &now
	if call.allowsWrite(revoked, process.WriteRequest(input), false) || call.canReceive(revoked) {
		t.Fatal("post-reply check allowed revoked execution")
	}
	other := finished
	other.Initiator = uuid.NewV7()
	if call.allowsWrite(other, process.WriteRequest(input), false) || call.canReceive(other) {
		t.Fatal("post-reply check allowed wrong initiator")
	}
}
