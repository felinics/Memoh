package connect

import (
	"testing"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

const testExecutionID = "exec_01h455vb4pex5vsknk084sn02q"

func TestCommandsRequireCanonicalExecutionID(t *testing.T) {
	t.Parallel()
	conn := Conn{capabilities: []string{capabilityPTY}}
	msg := &linkv1.Command{
		Id: "command", ExecutionId: testExecutionID, StartSequence: 7,
		Operation: &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{Spec: &linkv1.SpawnSpec{Script: "true"}}},
	}
	if cmd := conn.commandFromProto(msg); cmd.Kind != upstream.CommandSpawn || cmd.ExecutionID != testExecutionID || cmd.Spawn.Script != "true" {
		t.Fatalf("valid spawn lost its identity: %+v", cmd)
	}
	for _, id := range []string{
		"", "trm_01h455vb4pex5vsknk084sn02q", uuid.NewV7().String(),
		"exec_00000000000000000000000000", "exec_81h455vb4pex5vsknk084sn02q",
		"exec_01h455vb4pex5vsknk084sn02", "exec_01h455vb4pex5vsknk084sn02Q", "exec_01h455vb4pex5vsknk084sn02i",
	} {
		msg.ExecutionId = id
		cmd := conn.commandFromProto(msg)
		if cmd.ID != msg.GetId() || cmd.Kind != 0 || cmd.File != nil || cmd.Spawn.Script != "" {
			t.Fatalf("invalid execution ID %q did not yield an error-only command: %+v", id, cmd)
		}
	}
}

func TestIncompleteCommandsCannotRun(t *testing.T) {
	t.Parallel()
	kill := &linkv1.KillCommand{}
	kill.ProtoReflect().SetUnknown([]byte{8, 1})
	retired := &linkv1.SpawnCommand{Spec: &linkv1.SpawnSpec{Script: "sh"}}
	retired.ProtoReflect().SetUnknown([]byte{3 << 3, 1})
	for _, msg := range []*linkv1.Command{
		{},
		{Operation: &linkv1.Command_Spawn{}},
		{Operation: &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{Spec: &linkv1.SpawnSpec{}}}},
		{Operation: &linkv1.Command_Spawn{Spawn: retired}},
		{Operation: &linkv1.Command_Kill{}},
		{Operation: &linkv1.Command_WriteStdin{}},
		{Operation: &linkv1.Command_ReadOutput{}},
		{Operation: &linkv1.Command_ReadOutput{ReadOutput: &linkv1.ReadOutputCommand{Offset: -1}}},
		{Operation: &linkv1.Command_ReadOutput{ReadOutput: &linkv1.ReadOutputCommand{Limit: -1}}},
		{Operation: &linkv1.Command_Kill{Kill: kill}},
		{Operation: &linkv1.Command_WriteStdin{WriteStdin: &linkv1.WriteStdinCommand{WriteId: uuid.Nil().String(), Data: []byte("input")}}},
		{Operation: &linkv1.Command_WriteStdin{WriteStdin: &linkv1.WriteStdinCommand{WriteId: uuid.NewV7().String()}}},
	} {
		msg.Id, msg.ExecutionId, msg.StartSequence = "command", testExecutionID, 7
		conn := Conn{capabilities: []string{capabilityPTY}}
		cmd := conn.commandFromProto(msg)
		if cmd.ID != msg.GetId() || cmd.Kind != 0 || cmd.File != nil {
			t.Fatalf("invalid %T was not rejected: %+v", msg.GetOperation(), cmd)
		}
	}
}

func TestCommandResultsCannotChangeOperations(t *testing.T) {
	t.Parallel()
	rng := &upstream.OutputRange{}
	for _, tc := range []struct {
		kind  upstream.CommandKind
		reply upstream.Reply
	}{
		{upstream.CommandKill, upstream.Reply{}},
		{upstream.CommandKill, upstream.Reply{Status: 99}},
		{upstream.CommandSpawn, upstream.Reply{Status: upstream.ReplyOK, OutputRange: rng}},
		{upstream.CommandReadOutput, upstream.Reply{Status: upstream.ReplyOK}},
		{upstream.CommandReadOutput, upstream.Reply{Status: upstream.ReplyError, OutputRange: rng}},
		{upstream.CommandReadOutput, upstream.Reply{Status: upstream.ReplyOK, OutputRange: &upstream.OutputRange{Offset: -1}}},
		{upstream.CommandWriteStdin, upstream.Reply{Status: upstream.ReplyOK, OutputRange: rng}},
		{0, upstream.Reply{Status: upstream.ReplyOK}},
	} {
		tc.reply.CommandID = "command"
		if got := commandReply(tc.kind, tc.reply); got != nil {
			t.Fatalf("operation %d accepted an invalid result: %v", tc.kind, got)
		}
	}
}

func TestEmptyOutputRangeRoundTripsOnWire(t *testing.T) {
	t.Parallel()
	r := upstream.Reply{CommandID: "read", Status: upstream.ReplyOK, OutputRange: &upstream.OutputRange{Offset: 42, EOF: true}}
	raw, err := proto.Marshal(commandReply(upstream.CommandReadOutput, r))
	if err != nil {
		t.Fatal(err)
	}
	var reply linkv1.CommandReply
	if err = proto.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	got, ok := reply.GetResult().(*linkv1.CommandReply_Range)
	if !ok || len(got.Range.GetData()) != 0 || got.Range.GetOffset() != 42 || !got.Range.GetEof() {
		t.Fatalf("unexpected range reply: %v", &reply)
	}
}

func TestWriteResultsRemainDistinctOnTheWire(t *testing.T) {
	t.Parallel()
	for status, want := range map[upstream.ReplyStatus]linkv1.ReplyStatus{
		upstream.ReplyOK:         linkv1.ReplyStatus_REPLY_STATUS_OK,
		upstream.ReplyNotApplied: linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED,
		upstream.ReplyUnknown:    linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME,
		upstream.ReplyStaleBoot:  linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT,
		upstream.ReplyNotFound:   linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND,
	} {
		got := commandReply(upstream.CommandWriteStdin, upstream.Reply{CommandID: "w", Status: status})
		if got.GetStatus() != want {
			t.Fatalf("status %s mapped to %s, want %s", status, got.GetStatus(), want)
		}
	}
}
