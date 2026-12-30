package link

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io/fs"
	"reflect"
	"testing"
	"time"
	"uuid"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func forwardingKeys(t *testing.T) *crypto.Keyring {
	t.Helper()
	keys, err := crypto.NewKeyringFromSecret("test", rand.Text()+rand.Text(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestForwardedSpawnAuthenticatesModeScopeAndReceipt(t *testing.T) {
	t.Parallel()
	keys, workspace := forwardingKeys(t), public.NewWorkspaceID()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 2, Epoch: 7}
	actor := uuid.NewV7()
	proof := make([]byte, 32)
	proof[0] = 9
	job := shared.ForwardedSpawn{
		TenantID: uuid.NewV7(), ExecutionID: domain.NewExecutionID(), ExpiresAt: time.Now().Add(time.Second).UnixMilli(),
		Command: shared.SpawnCommand{
			Initiator: actor, InitiatorType: "customer", AccessRevision: 9, TimeoutNanos: 123456789, ToolProof: proof,
			Scope: domain.Caller{MemberID: actor, Session: true}, Script: "echo hi",
			Directories: []string{"project", "src"}, Dir: "sub", Env: map[string]string{"EMPTY": "", "EQUALS": "a=b"},
		},
	}
	req, err := SealSpawn(keys, route, workspace, job)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(req)
	if err != nil || bytes.Contains(raw, job.Command.ToolProof) {
		t.Fatal("process proof escaped the sealed command", err)
	}
	got, err := openSpawn(keys, route, workspace, req)
	if err != nil || !reflect.DeepEqual(got, job) {
		t.Fatal("changed spawn identity, scope or options", err)
	}
	binding := spawnBinding(route, workspace, job)
	receipt, err := spawnReceipt(keys, got, binding)
	if err != nil || !confirmedSpawn(keys, receipt, job, binding) || confirmedSpawn(keys, nil, job, binding) {
		t.Fatal("missing or invalid receipt handling", err)
	}
	other := job
	other.ExecutionID = domain.NewExecutionID()
	if confirmedSpawn(keys, receipt, other, spawnBinding(route, workspace, other)) || confirmedSpawn(keys, receipt, other, binding) {
		t.Fatal("confirmed another execution")
	}
	for _, mutate := range []func(*forwardingv1.ForwardSpawnRequest){
		func(r *forwardingv1.ForwardSpawnRequest) { r.ExecutionId = other.ExecutionID.String() },
		func(r *forwardingv1.ForwardSpawnRequest) { r.ExecutionId = job.ExecutionID.UUID().String() },
		func(r *forwardingv1.ForwardSpawnRequest) { r.TenantId = uuid.NewV7().String() },
		func(r *forwardingv1.ForwardSpawnRequest) { r.ExpiresUnixMillis++ },
		func(r *forwardingv1.ForwardSpawnRequest) { r.SealedCommand = receipt.GetSealedReply() },
	} {
		bad := proto.CloneOf(req)
		mutate(bad)
		if _, err = openSpawn(keys, route, workspace, bad); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatal("accepted a changed spawn or another message type")
		}
	}
	var body forwardingv1.Spawn
	if err = openPayload(keys, req.GetSealedCommand(), binding, &body); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{31, 33} {
		malformed := proto.CloneOf(&body)
		malformed.Spec.ToolCredential = make([]byte, size)
		req.SealedCommand, err = sealPayload(keys, malformed, binding)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = openSpawn(keys, route, workspace, req); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatal("accepted a malformed tool credential from a forwarding peer")
		}
	}
	body.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 5, protowire.VarintType), 1))
	req.SealedCommand, err = sealPayload(keys, &body, binding)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = openSpawn(keys, route, workspace, req); !errors.Is(err, process.ErrCommandUnreadable) {
		t.Fatal("accepted unknown field in forwarded spawn")
	}
}

func TestForwardedKeyDoesNotControlIssuersTerminal(t *testing.T) {
	t.Parallel()
	keys, workspace := forwardingKeys(t), public.NewWorkspaceID()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 3, Epoch: 4}
	key, issuer := uuid.NewV7(), uuid.NewV7()
	job := shared.ForwardedSpawn{
		TenantID: uuid.NewV7(), ExecutionID: domain.NewExecutionID(), ExpiresAt: time.Now().Add(time.Second).UnixMilli(),
		Command: shared.SpawnCommand{Initiator: key, InitiatorType: "machine", Scope: domain.Caller{MemberID: issuer}, Script: "sh"},
	}
	wire, err := SealSpawn(keys, route, workspace, job)
	if err != nil {
		t.Fatal(err)
	}
	got, err := openSpawn(keys, route, workspace, wire)
	if err != nil || got.Command.Initiator != key || got.Command.InitiatorType != "machine" || got.Command.Scope != job.Command.Scope {
		t.Fatal("spawn confused the credential and its issuer", err)
	}
	input := holderInput{WriteID: uuid.NewV7(), Data: []byte("x")}
	call := holderCall{
		ID: uuid.NewV7(), Execution: job.ExecutionID, ProcessBoot: route.Start, ActorType: got.Command.InitiatorType, Payload: input,
		Access: shared.ForwardAccess{Tenant: job.TenantID, Principal: got.Command.Initiator, Scope: got.Command.Scope},
	}
	sealed, err := sealCall(keys, call, workspace, route)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openCall(keys, sealed, workspace, route)
	if err != nil || opened.Access != call.Access {
		t.Fatal("input lost the key or issuer", err)
	}
	execution := domain.Execution{ID: job.ExecutionID, InitiatorType: "machine", Initiator: key}
	if !opened.allowsWrite(execution, process.WriteRequest(input), true) {
		t.Fatal("original credential lost its own terminal")
	}
	execution.Initiator, execution.InitiatorType = issuer, "customer"
	if opened.allowsWrite(execution, process.WriteRequest(input), true) {
		t.Fatal("credential controlled its issuer's terminal")
	}
}

func TestHolderPreservesCommandsAndResults(t *testing.T) {
	t.Parallel()
	actor := uuid.NewV7()
	access := shared.ForwardAccess{
		Tenant: uuid.NewV7(), Principal: actor, Revision: 13,
		Scope: domain.Caller{MemberID: actor, Session: true},
	}
	execution := domain.NewExecutionID()
	data := []byte{0, 255, 2}
	for _, tc := range []struct {
		call  holderCall
		reply holderReply
	}{
		{holderCall{Payload: holderProbe{}}, holderReply{CLI: true, Environment: public.EnvironmentInfo{Availability: public.Online, OS: "linux", Arch: "arm64", Files: true, Process: true, PTY: true, ProcessInspection: true, OutputHistory: true}}},
		{holderCall{ActorType: "customer", Payload: holderInput{WriteID: uuid.NewV7(), Data: data}}, holderReply{Outcome: domain.WriteFailed}},
		{holderCall{ActorType: "customer", Payload: holderInput{WriteID: uuid.NewV7(), CloseStdin: true}}, holderReply{Outcome: domain.WriteOK}},
		{holderCall{Payload: holderKill{}}, holderReply{}},
		{holderCall{Payload: holderOutput{Offset: 45, Limit: 6}}, holderReply{Output: domain.OutputChunk{Data: data, Segments: []public.OutputSegment{{Stream: public.StreamStdout, Length: 1}, {Stream: public.StreamStderr, Length: 2}}, Offset: 45, NextOffset: 48, EOF: true}}},
	} {
		t.Run(tc.call.Payload.replyScope(), func(t *testing.T) {
			tc.call.Access = access
			if _, probe := tc.call.Payload.(holderProbe); !probe {
				tc.call.Execution, tc.call.ProcessBoot = execution, 6
			}
			requireHolderRoundTrip(t, tc.call, tc.reply)
		})
	}
}

func requireHolderRoundTrip(t *testing.T, call holderCall, reply holderReply) {
	t.Helper()
	keys := forwardingKeys(t)
	workspace, route := public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 6, Epoch: 9}
	binding := callBinding(workspace, route)
	call.ID, call.Expires = uuid.NewV7(), time.Now().Add(time.Second).UnixMilli()
	sealed, err := sealCall(keys, call, workspace, route)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := openCall(keys, sealed, workspace, route)
	if err != nil || !reflect.DeepEqual(call, decoded) {
		t.Fatal("holder request lost identity, revision or operation fields", err)
	}
	reply.setStatus(nil)
	response, err := sealReply(keys, decoded, reply, binding)
	if err != nil {
		t.Fatal(err)
	}
	got, err := openReply(keys, call, response, binding)
	if err != nil || got.Status != reply.Status || got.Environment != reply.Environment || got.CLI != reply.CLI || got.Outcome != reply.Outcome ||
		!reflect.DeepEqual(got.Output, reply.Output) || !equalFileResult(got.File, reply.File) {
		t.Fatal("holder reply changed the result", err)
	}
}

func equalFileResult(got, want files.Result) bool {
	for _, cause := range fileFailures {
		if errors.Is(got.PatchError, cause) != errors.Is(want.PatchError, cause) {
			return false
		}
	}
	return got.Info == want.Info && got.Revision == want.Revision && reflect.DeepEqual(got.Data, want.Data) &&
		got.NextCursor == want.NextCursor && reflect.DeepEqual(got.Entries, want.Entries) && got.Path == want.Path &&
		reflect.DeepEqual(got.Patch, want.Patch) && errors.Is(got.PatchError, want.PatchError)
}

func TestHolderPreservesFileOperationsAndKeyScope(t *testing.T) {
	t.Parallel()
	subject := uuid.NewV7()
	access := shared.ForwardAccess{
		Tenant: uuid.NewV7(), Principal: uuid.NewV7(), Revision: 7,
		Scope: domain.Caller{MemberID: subject},
	}
	data := []byte{0, 255, 7}
	entry := public.FileInfo{Name: "name", Mode: 0o640, Size: 5, ModTime: time.Unix(20, 42)}
	for _, req := range []files.Request{
		{Action: files.Stat},
		{Action: files.StatTarget},
		{Action: files.Read},
		{Action: files.Read, Offset: 2, Limit: 5},
		{Action: files.List, Cursor: "next", Limit: 2},
		{Action: files.Readlink},
		{Action: files.Canonicalize},
		{Action: files.Write, Data: data, Mode: 0o640},
		{Action: files.Create, Data: data, Mode: 0o600},
		{Action: files.Mkdir, Mode: 0o755},
		{Action: files.Chmod, Mode: 0o700},
		{Action: files.Copy, Destination: "target"},
		{Action: files.Rename, Destination: "target"},
		{Action: files.Move, Destination: "target"},
		{Action: files.Remove},
		{Action: files.RemoveAll},
		{Action: files.ApplyPatch, Data: []byte("*** Begin Patch\n*** Add File: new\n+line\n*** End Patch")},
	} {
		t.Run(string(req.Action), func(t *testing.T) {
			req.Path, req.Directories, req.AccessRevision = "source", []string{"base", "sub"}, access.Revision
			var out files.Result
			switch req.Action {
			case files.ApplyPatch:
				req.Path = ""
				out.Patch = &patch.Result{Changes: []patch.Change{{Operation: "add", Status: patch.Applied, Added: 1}}}
			case files.Stat, files.StatTarget:
				out.Info = entry
				out.Info.Mode |= fs.ModeSymlink
			case files.Read:
				out.Info, out.Data = entry, data
				if req.Limit > 0 {
					out.Revision = "v1"
				} else {
					out.Info.Size = int64(len(data))
				}
			case files.List:
				out.Entries, out.NextCursor = []public.FileInfo{entry}, "next page"
			case files.Readlink, files.Canonicalize:
				out.Path = "resolved"
			case files.Write, files.Create, files.Copy, files.Mkdir, files.Chmod, files.Rename, files.Move, files.Remove, files.RemoveAll:
				// Success has no payload.
			}
			requireHolderRoundTrip(t, holderCall{Access: access, Payload: holderFile{Request: req}}, holderReply{File: out})
		})
	}
}

func TestFileMutationReplyShape(t *testing.T) {
	t.Parallel()
	keys := forwardingKeys(t)
	binding := callBinding(public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 2, Epoch: 4})
	for _, tc := range []struct {
		name   string
		action files.Action
		reply  *linkv1.FileSystemReply
		want   error
	}{
		{"empty", files.Write, &linkv1.FileSystemReply{}, nil},
		{"info", files.Write, &linkv1.FileSystemReply{Info: &linkv1.FileEntry{}}, public.ErrOutcomeUnknown},
		{"data", files.Create, &linkv1.FileSystemReply{Data: []byte("a")}, public.ErrOutcomeUnknown},
		{"entries", files.Mkdir, &linkv1.FileSystemReply{Entries: []*linkv1.FileEntry{{Name: "a"}}}, public.ErrOutcomeUnknown},
		{"cursor", files.RemoveAll, &linkv1.FileSystemReply{NextCursor: "next"}, public.ErrOutcomeUnknown},
		{"path", files.Move, &linkv1.FileSystemReply{Path: "target"}, public.ErrOutcomeUnknown},
		{"revision", files.Remove, &linkv1.FileSystemReply{Revision: "v1"}, public.ErrOutcomeUnknown},
		{"read", files.Copy, &linkv1.FileSystemReply{Info: &linkv1.FileEntry{Size: 1}, Data: []byte("a")}, public.ErrOutcomeUnknown},
		{"conflict", files.Rename, &linkv1.FileSystemReply{Status: linkv1.FileStatus_FILE_STATUS_CONFLICT}, public.ErrRevisionConflict},
		{"conflict with data", files.Chmod, &linkv1.FileSystemReply{Status: linkv1.FileStatus_FILE_STATUS_CONFLICT, Data: []byte("a")}, public.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := files.Request{Action: tc.action, Path: "source"}
			call := holderCall{ID: uuid.NewV7(), Payload: holderFile{Request: req}}
			tc.reply.Id = call.ID.String()
			if tc.reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_UNSPECIFIED {
				tc.reply.Status = linkv1.FileStatus_FILE_STATUS_OK
			}
			local, err := decodeFileReply(req, tc.reply)
			if !errors.Is(err, tc.want) || !equalFileResult(local, files.Result{}) {
				t.Errorf("local: got %+v, %v; want empty result, %v", local, err, tc.want)
			}
			body := &forwardingv1.Reply{Result: &forwardingv1.Reply_File{File: tc.reply}}
			sealed, err := sealPayload(keys, body, call.replyBinding(binding))
			if err != nil {
				t.Fatal(err)
			}
			got, err := openReply(keys, call, sealed, binding)
			if err != nil || !errors.Is(got.result(), tc.want) || !equalFileResult(got.File, files.Result{}) {
				t.Fatalf("forwarded: got %+v, %v (%v); want empty result, %v", got.File, got.result(), err, tc.want)
			}
		})
	}
}

func TestHolderPreservesFileErrors(t *testing.T) {
	t.Parallel()
	keys := forwardingKeys(t)
	binding := callBinding(public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 2, Epoch: 4})
	for _, tc := range []struct {
		request files.Request
		status  linkv1.FileStatus
		want    error
	}{
		{files.Request{Action: files.List, Cursor: "next", Limit: 2}, linkv1.FileStatus_FILE_STATUS_CONFLICT, public.ErrRevisionConflict},
		{files.Request{Action: files.Read, Limit: 8}, linkv1.FileStatus_FILE_STATUS_CONFLICT, public.ErrRevisionConflict},
		{files.Request{Action: files.Read, Limit: 8}, linkv1.FileStatus_FILE_STATUS_IO_ERROR, public.ErrFileIO},
		{files.Request{Action: files.Read}, linkv1.FileStatus_FILE_STATUS_NOT_FOUND, fs.ErrNotExist},
		{files.Request{Action: files.Create}, linkv1.FileStatus_FILE_STATUS_EXISTS, fs.ErrExist},
		{files.Request{Action: files.Remove}, linkv1.FileStatus_FILE_STATUS_DENIED, fs.ErrPermission},
		{files.Request{Action: files.Write}, linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME, public.ErrOutcomeUnknown},
	} {
		t.Run(string(tc.request.Action)+"/"+tc.status.String(), func(t *testing.T) {
			tc.request.Path = "source"
			call := holderCall{ID: uuid.NewV7(), Payload: holderFile{Request: tc.request}}
			var reply holderReply
			result, err := decodeFileReply(tc.request, &linkv1.FileSystemReply{Id: call.ID.String(), Status: tc.status})
			if !errors.Is(err, tc.want) || result.Revision != "" {
				t.Fatalf("daemon error: got %v, want %v without a revision", err, tc.want)
			}
			reply.setStatus(err)
			sealed, err := sealReply(keys, call, reply, binding)
			if err != nil {
				t.Fatal(err)
			}
			got, err := openReply(keys, call, sealed, binding)
			if err != nil || !errors.Is(got.result(), tc.want) || got.File.Revision != "" {
				t.Fatalf("forwarded error: got %v (%v), want %v without a revision", got.result(), err, tc.want)
			}
		})
	}
}

func TestHolderRejectsAmbiguousOrUnauthorizedOperations(t *testing.T) {
	t.Parallel()
	keys, actor := forwardingKeys(t), uuid.NewV7()
	workspace, route := public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 2, Epoch: 4}
	binding := callBinding(workspace, route)
	call := &forwardingv1.Call{
		TenantId: uuid.NewV7().String(), Access: encodeAccess(actor, "customer", 1, domain.Caller{MemberID: actor, Session: true}),
		ExpiresUnixMillis: time.Now().Add(time.Second).UnixMilli(),
		Operation: &forwardingv1.Call_File{File: &linkv1.FileSystemRequest{
			Id: uuid.NewV7().String(), Operation: &linkv1.FileSystemRequest_Remove{Remove: &linkv1.FileRemove{Path: "target"}},
		}},
	}
	retiredRevision := func(field protowire.Number, value string) []byte {
		return protowire.AppendString(protowire.AppendTag(nil, field, protowire.BytesType), value)
	}
	for name, mutate := range map[string]func(*forwardingv1.Call){
		"no operation":         func(c *forwardingv1.Call) { c.Operation = nil },
		"no file operation":    func(c *forwardingv1.Call) { c.GetFile().Operation = nil },
		"retired call field":   func(c *forwardingv1.Call) { c.ProtoReflect().SetUnknown(retiredRevision(4, "obsolete")) },
		"retired caller field": func(c *forwardingv1.Call) { c.GetAccess().ProtoReflect().SetUnknown([]byte{0x20, 1}) },
		"missing id":           func(c *forwardingv1.Call) { c.GetFile().Id = "" },
		"zero principal":       func(c *forwardingv1.Call) { c.Access.PrincipalId = uuid.Nil().String() },
		"missing member":       func(c *forwardingv1.Call) { c.Access.MemberId = "" },
		"zero member":          func(c *forwardingv1.Call) { c.Access.MemberId = uuid.Nil().String() },
		"another member":       func(c *forwardingv1.Call) { c.Access.MemberId = uuid.NewV7().String() },
		"machine session":      func(c *forwardingv1.Call) { c.Access.ActorType = "machine" },
		"customer credential":  func(c *forwardingv1.Call) { c.Access.Session = false },
		"negative revision":    func(c *forwardingv1.Call) { c.Access.Revision = -1 },
		"empty revision": func(c *forwardingv1.Call) {
			c.GetFile().GetRemove().ProtoReflect().SetUnknown(retiredRevision(2, ""))
		},
		"conditional remove": func(c *forwardingv1.Call) {
			c.GetFile().GetRemove().ProtoReflect().SetUnknown(retiredRevision(2, "v1"))
		},
		"conditional move": func(c *forwardingv1.Call) {
			move := &linkv1.FileMove{Path: "source", Destination: "target"}
			move.ProtoReflect().SetUnknown(retiredRevision(3, "v1"))
			c.GetFile().Operation = &linkv1.FileSystemRequest_Move{Move: move}
		},
		"conditional write": func(c *forwardingv1.Call) {
			write := &linkv1.FileWrite{Path: "target", Data: []byte("replacement")}
			write.ProtoReflect().SetUnknown(retiredRevision(4, "v1"))
			c.GetFile().Operation = &linkv1.FileSystemRequest_Write{Write: write}
		},
		"unknown option": func(c *forwardingv1.Call) {
			c.GetFile().GetRemove().ProtoReflect().SetUnknown([]byte{0x78, 1})
		},
		"unknown operation": func(c *forwardingv1.Call) {
			c.GetFile().ProtoReflect().SetUnknown([]byte{0xda, 1, 0})
		},
		"spawn without claim": func(c *forwardingv1.Call) {
			c.Operation = &forwardingv1.Call_Command{Command: &linkv1.Command{
				Id: uuid.NewV7().String(), ExecutionId: domain.NewExecutionID().String(), StartSequence: 2,
				Operation: &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{Spec: &linkv1.SpawnSpec{Script: "true", ToolCredential: make([]byte, 32)}}},
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := proto.CloneOf(call)
			mutate(bad)
			sealed, err := sealPayload(keys, bad, binding)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = openCall(keys, sealed, workspace, route); !errors.Is(err, process.ErrCommandUnreadable) {
				t.Fatal("holder accepted malformed operation")
			}
		})
	}
}

func TestHolderRequiresMatchingReplyEvenForEmptyOutput(t *testing.T) {
	t.Parallel()
	keys := forwardingKeys(t)
	binding := callBinding(public.NewWorkspaceID(), shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2})
	call := holderCall{
		ID: uuid.NewV7(), Expires: time.Now().Add(time.Second).UnixMilli(), Execution: domain.NewExecutionID(), ProcessBoot: 1,
		Access:  clientExecutionAccess(uuid.NewV7(), 0),
		Payload: holderOutput{Limit: 1, Offset: 7},
	}
	sealed, err := sealReply(keys, call, holderReply{Status: "ok", Output: domain.OutputChunk{Offset: 7, NextOffset: 7}}, binding)
	if err != nil {
		t.Fatal(err)
	}
	got, err := openReply(keys, call, sealed, binding)
	if err != nil || got.result() != nil || len(got.Output.Data) != 0 || got.Output.Offset != 7 || got.Output.NextOffset != 7 {
		t.Fatal("explicit empty output must preserve the cursor", err)
	}
	for _, change := range []func(*holderCall){
		func(c *holderCall) { c.ID = uuid.NewV7() },
		func(c *holderCall) { c.Payload = holderKill{} },
		func(c *holderCall) { c.Execution = domain.NewExecutionID() },
		func(c *holderCall) { c.Expires++ },
		func(c *holderCall) { c.Access.Tenant = uuid.NewV7() },
		func(c *holderCall) { c.Access.Principal = uuid.NewV7() },
		func(c *holderCall) { c.Access.Scope.MemberID = uuid.NewV7() },
		func(c *holderCall) { c.Access.Scope.Session = !c.Access.Scope.Session },
		func(c *holderCall) { c.Access.Revision++ },
		func(c *holderCall) { c.ProcessBoot++ },
	} {
		other := call
		change(&other)
		if _, err = openReply(keys, other, sealed, binding); err == nil {
			t.Fatal("accepted a reply for another operation")
		}
	}
	for _, bad := range []*forwardingv1.Reply{
		{},
		{Result: &forwardingv1.Reply_Failure{Failure: "ok"}},
		{Result: &forwardingv1.Reply_Command{Command: &linkv1.CommandReply{CommandId: call.ID.String()}}},
		{Result: &forwardingv1.Reply_Command{Command: &linkv1.CommandReply{CommandId: call.ID.String(), Result: &linkv1.CommandReply_Status{Status: linkv1.ReplyStatus_REPLY_STATUS_OK}}}},
		{Result: &forwardingv1.Reply_Command{Command: &linkv1.CommandReply{CommandId: call.ID.String(), Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{Offset: 7, Data: []byte{1, 2}}}}}},
		{Result: &forwardingv1.Reply_Command{Command: &linkv1.CommandReply{CommandId: call.ID.String(), Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{
			Offset: 7, Data: []byte{1}, Segments: []*linkv1.OutputSegment{{Stream: linkv1.OutputStream_OUTPUT_STREAM_STDOUT, Length: 2}},
		}}}}},
		{Result: &forwardingv1.Reply_Command{Command: &linkv1.CommandReply{CommandId: uuid.NewV7().String(), Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{Offset: 7}}}}},
		{Result: &forwardingv1.Reply_File{File: &linkv1.FileSystemReply{Id: call.ID.String(), Status: linkv1.FileStatus_FILE_STATUS_OK}}},
	} {
		sealed, err = sealPayload(keys, bad, call.replyBinding(binding))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = openReply(keys, call, sealed, binding); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatal("accepted an invalid result as output")
		}
	}
}
