package clikit_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
)

var (
	idempotentReqDesc = mustBuildIdempotentReqDesc()
	enumAndMapReqDesc = mustBuildEnumAndMapReqDesc()
)

type idempotentReq struct {
	msg *dynamicpb.Message
}

type enumAndMapReq struct {
	msg *dynamicpb.Message
}

func (r *idempotentReq) ProtoReflect() protoreflect.Message {
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(idempotentReqDesc)
	}
	return r.msg
}

func (r *idempotentReq) getField(name string) string {
	m := r.ProtoReflect()
	return m.Get(m.Descriptor().Fields().ByName(protoreflect.Name(name))).String()
}

func (r *enumAndMapReq) ProtoReflect() protoreflect.Message {
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(enumAndMapReqDesc)
	}
	return r.msg
}

func mustBuildEnumAndMapReqDesc() protoreflect.MessageDescriptor {
	fdp := &descriptorpb.FileDescriptorProto{
		Name:    new("sample_enum_map.proto"),
		Package: new("sample.v1"),
		Syntax:  new("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{
			{
				Name: new("SampleTier"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: new("SAMPLE_TIER_UNSPECIFIED"), Number: new(int32(0))},
					{Name: new("SAMPLE_TIER_DIGEST_OPT_OUT"), Number: new(int32(1))},
					{Name: new("SAMPLE_TIER_SERVICE_MANDATORY"), Number: new(int32(2))},
				},
			},
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: new("EnumAndMapRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:     new("tier"),
						Number:   new(int32(1)),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(),
						TypeName: new(".sample.v1.SampleTier"),
						JsonName: new("tier"),
					},
					{
						Name:     new("flags"),
						Number:   new(int32(2)),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: new(".sample.v1.EnumAndMapRequest.FlagsEntry"),
						JsonName: new("flags"),
					},
					{
						Name:     new("counts"),
						Number:   new(int32(3)),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: new(".sample.v1.EnumAndMapRequest.CountsEntry"),
						JsonName: new("counts"),
					},
				},
				NestedType: []*descriptorpb.DescriptorProto{
					{
						Name:    new("FlagsEntry"),
						Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
						Field: []*descriptorpb.FieldDescriptorProto{
							{
								Name:     new("key"),
								Number:   new(int32(1)),
								Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
								Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
								JsonName: new("key"),
							},
							{
								Name:     new("value"),
								Number:   new(int32(2)),
								Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
								Type:     descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(),
								JsonName: new("value"),
							},
						},
					},
					{
						Name:    new("CountsEntry"),
						Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
						Field: []*descriptorpb.FieldDescriptorProto{
							{
								Name:     new("key"),
								Number:   new(int32(1)),
								Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
								Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
								JsonName: new("key"),
							},
							{
								Name:     new("value"),
								Number:   new(int32(2)),
								Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
								Type:     descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
								JsonName: new("value"),
							},
						},
					},
				},
			},
		},
	}
	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		panic(err)
	}
	return fd.Messages().ByName("EnumAndMapRequest")
}

func mustBuildIdempotentReqDesc() protoreflect.MessageDescriptor {
	fdp := &descriptorpb.FileDescriptorProto{
		Name:    new("sample_idempotent.proto"),
		Package: new("sample.v1"),
		Syntax:  new("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: new("IdempotentRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:     new("label"),
						Number:   new(int32(1)),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName: new("label"),
					},
					{
						Name:     new("idempotency_key"),
						Number:   new(int32(2)),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName: new("idempotencyKey"),
					},
				},
			},
		},
	}
	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		panic(err)
	}
	return fd.Messages().ByName("IdempotentRequest")
}

func TestOutputFormatsTypedResultAndFieldProjection(t *testing.T) {
	t.Parallel()

	type nestedUser struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	type itemPayload struct {
		ID      string     `json:"id"`
		Active  bool       `json:"active"`
		Retries int        `json:"retries"`
		User    nestedUser `json:"user"`
	}

	res := clikit.Result{
		Data: itemPayload{
			ID:      "it_1",
			Active:  true,
			Retries: 3,
			User:    nestedUser{Email: "alice@example.test", Role: "owner"},
		},
		View: clikit.Fields{
			{Key: "id", Value: "it_1"},
			{Key: "active", Value: "true"},
			{Key: "user.email", Value: "alice@example.test"},
		},
	}

	// Table mode renders View with --fields filtering.
	var tableBuf bytes.Buffer
	pt := &clikit.Printer{W: &tableBuf, Format: clikit.FormatTable, Fields: []string{"id", "user.email"}}
	if err := pt.Print(res); err != nil {
		t.Fatalf("Print table: %v", err)
	}
	if !strings.Contains(tableBuf.String(), "it_1") || strings.Contains(tableBuf.String(), "active") {
		t.Fatalf("unexpected filtered table view:\n%s", tableBuf.String())
	}

	// JSON mode emits real typed JSON values (booleans & numbers, NOT strings!).
	var jsonBuf bytes.Buffer
	pj := &clikit.Printer{W: &jsonBuf, Format: clikit.FormatJSON, Compact: true}
	if err := pj.Print(res); err != nil {
		t.Fatalf("Print json: %v", err)
	}
	raw := strings.TrimSpace(jsonBuf.String())
	if strings.Contains(raw, "\n") {
		t.Fatalf("expected compact single-line JSON, got:\n%s", raw)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("unmarshal typed json: %v", err)
	}
	if active, ok := decoded["active"].(bool); !ok || !active {
		t.Fatalf("expected boolean active=true, got %T %v", decoded["active"], decoded["active"])
	}
	if retries, ok := decoded["retries"].(float64); !ok || retries != 3 {
		t.Fatalf("expected numeric retries=3, got %T %v", decoded["retries"], decoded["retries"])
	}

	// --fields dotted path projection on single object.
	var projBuf bytes.Buffer
	pp := &clikit.Printer{W: &projBuf, Format: clikit.FormatJSON, Compact: true, Fields: []string{"id", "user.email"}}
	if err := pp.Print(res); err != nil {
		t.Fatalf("Print projected json: %v", err)
	}
	if got := strings.TrimSpace(projBuf.String()); got != `{"id":"it_1","user":{"email":"alice@example.test"}}` {
		t.Fatalf("projected json = %s", got)
	}

	// --fields projection on list envelope preserves sibling pagination metadata.
	envData := map[string]any{
		"items": []itemPayload{
			{ID: "1", Active: true, Retries: 1, User: nestedUser{Email: "a@example.test", Role: "admin"}},
			{ID: "2", Active: false, Retries: 2, User: nestedUser{Email: "b@example.test", Role: "member"}},
		},
		"next_page_token": "cur_next",
		"truncated":       true,
	}
	var envBuf bytes.Buffer
	pe := &clikit.Printer{W: &envBuf, Format: clikit.FormatJSON, Compact: true, Fields: []string{"id", "user.email"}}
	if err := pe.Print(envData); err != nil {
		t.Fatalf("Print envelope: %v", err)
	}
	wantEnv := `{"items":[{"id":"1","user":{"email":"a@example.test"}},{"id":"2","user":{"email":"b@example.test"}}],"next_page_token":"cur_next","truncated":true}`
	if got := strings.TrimSpace(envBuf.String()); got != wantEnv {
		t.Fatalf("projected envelope =\n%s\nwant:\n%s", got, wantEnv)
	}

	// JSONL on slice emits one compact JSON object per line with projection.
	var jsonlBuf bytes.Buffer
	pl := &clikit.Printer{W: &jsonlBuf, Format: clikit.FormatJSONL, Fields: []string{"id", "active"}}
	sliceItems := []itemPayload{
		{ID: "1", Active: true, Retries: 9},
		{ID: "2", Active: false, Retries: 8},
	}
	if err := pl.Print(sliceItems); err != nil {
		t.Fatalf("Print jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(jsonlBuf.String(), "\n"), "\n")
	if len(lines) != 2 || lines[0] != `{"active":true,"id":"1"}` || lines[1] != `{"active":false,"id":"2"}` {
		t.Fatalf("unexpected jsonl lines: %v", lines)
	}

	// Table column filtering.
	tbl := &clikit.Table{
		Columns: []string{"id", "display name", "role"},
		Rows:    [][]string{{"u_1", "Alice", "owner"}},
	}
	var ftBuf bytes.Buffer
	if err := (&clikit.Printer{W: &ftBuf, Format: clikit.FormatTable, Fields: []string{"id", "display_name"}}).Print(tbl); err != nil {
		t.Fatalf("Print filtered table: %v", err)
	}
	if !strings.Contains(ftBuf.String(), "DISPLAY NAME") || strings.Contains(ftBuf.String(), "ROLE") {
		t.Fatalf("unexpected filtered table:\n%s", ftBuf.String())
	}

	// FormatAuto resolves to JSON on non-TTY stdout.
	var autoOut bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &autoOut
	app.Stderr = io.Discard
	app.Root.Add(&clikit.Command{
		Name:  "info",
		Short: "Info",
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			return inv.Print(clikit.Result{
				Data: map[string]bool{"ok": true},
				View: clikit.Message("OK"),
			})
		},
	})
	if err := app.Execute(t.Context(), []string{"info", "-o", "auto"}); err != nil {
		t.Fatalf("auto Execute: %v", err)
	}
	if !strings.Contains(autoOut.String(), `"ok": true`) {
		t.Fatalf("expected auto on non-TTY to render JSON, got:\n%s", autoOut.String())
	}

	if clikit.ColorEnabled(&tableBuf, func(string) string { return "" }) {
		t.Fatal("expected ColorEnabled false for non-TTY buffer")
	}
	if clikit.ColorEnabled(os.Stdout, func(k string) string {
		if k == "NO_COLOR" {
			return "1"
		}
		return ""
	}) {
		t.Fatal("expected ColorEnabled false when NO_COLOR set")
	}
}

func TestSchemaCommandAndDescribe(t *testing.T) {
	t.Parallel()

	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	fakeCreate := func(_ struct{}, _ context.Context, _ *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
		return &iamv1.CreateTenantResponse{}, nil
	}

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "Sample CLI")
	app.Version = "1.2.3"
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "server", EnvVar: "SAMPLE_SERVER", Description: "Server origin"},
	}

	teamGroup := &clikit.Command{Name: "team", Short: "Manage teams"}
	teamGroup.Add(
		clikit.Unary("create", "Create a team", fakeClient, fakeCreate,
			clikit.Args("display_name"),
			clikit.OptionalArgs("slug"),
			clikit.Annotate(clikit.Annotations{RequiresAuth: true}),
			clikit.Examples("sample team create Acme acme"),
		),
		&clikit.Command{Name: "secret-internal", Hidden: true, Short: "Hidden command", Run: func(context.Context, *clikit.Invocation) error { return nil }},
	)
	app.Root.Add(teamGroup)

	// 1. Root schema index omits hidden commands and includes built-in schema command.
	if err := app.Execute(t.Context(), []string{"schema", "--compact"}); err != nil {
		t.Fatalf("schema index: %v", err)
	}
	var idx clikit.SchemaIndex
	if err := json.Unmarshal(stdout.Bytes(), &idx); err != nil {
		t.Fatalf("unmarshal SchemaIndex: %v\n%s", err, stdout.String())
	}
	if idx.Name != "sample" || idx.Version != "1.2.3" {
		t.Fatalf("unexpected SchemaIndex header: %+v", idx)
	}
	paths := make([]string, 0, len(idx.Commands))
	for _, c := range idx.Commands {
		paths = append(paths, c.Path)
		if strings.Contains(c.Path, "secret-internal") {
			t.Fatalf("hidden command leaked into schema index: %+v", c)
		}
	}
	if !strings.Contains(strings.Join(paths, ","), "team create") || !strings.Contains(strings.Join(paths, ","), "schema") {
		t.Fatalf("missing expected paths in schema index: %v", paths)
	}

	// 2. Single command schema via `schema team create` and `team create --describe` match identically.
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"schema", "team", "create"}); err != nil {
		t.Fatalf("schema team create: %v", err)
	}
	viaSchema := stdout.String()

	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"team", "create", "--describe"}); err != nil {
		t.Fatalf("team create --describe: %v", err)
	}
	viaDescribe := stdout.String()
	if viaSchema != viaDescribe {
		t.Fatalf("schema output != --describe output:\n--- schema ---\n%s\n--- describe ---\n%s", viaSchema, viaDescribe)
	}

	var doc clikit.CommandSchema
	if err := json.Unmarshal([]byte(viaDescribe), &doc); err != nil {
		t.Fatalf("unmarshal CommandSchema: %v\n%s", err, viaDescribe)
	}
	if doc.Schema != clikit.JSONSchemaDraft202012 || doc.Type != "object" {
		t.Fatalf("unexpected JSON Schema header: %q %q", doc.Schema, doc.Type)
	}
	if !doc.Annotations.RequiresAuth || !doc.Annotations.SupportsDryRun {
		t.Fatalf("unexpected annotations: %+v", doc.Annotations)
	}
	if doc.Properties["display_name"] == nil || doc.Properties["dry-run"] == nil || doc.Properties["server"] == nil {
		t.Fatalf("expected arg, command flag, and global flag properties, got keys: %v", doc.Properties)
	}
	if doc.RequestSchema == nil || doc.RequestSchema.Properties["display_name"] == nil {
		t.Fatalf("expected proto request_schema with display_name, got %+v", doc.RequestSchema)
	}
	if doc.ResponseSchema == nil || len(doc.OutputFormats) != 4 || len(doc.ExitCodes) == 0 {
		t.Fatalf("incomplete CommandSchema metadata: response=%v formats=%v exit_codes=%d", doc.ResponseSchema != nil, doc.OutputFormats, len(doc.ExitCodes))
	}
}

func TestUnaryDryRunAutoIdempotencyAndExtraFlags(t *testing.T) {
	t.Parallel()

	called := false
	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) {
		called = true
		return struct{}{}, nil
	}
	var gotReq *iamv1.CreateTenantRequest
	fakeCreate := func(_ struct{}, _ context.Context, req *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
		gotReq = req
		return &iamv1.CreateTenantResponse{}, nil
	}

	var capturedFile string
	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &stdout
	app.Stderr = &stderr
	cmd := clikit.Unary(
		"create",
		"Create team",
		fakeClient,
		fakeCreate,
		clikit.OptionalArgs("display_name"),
		clikit.Require("display_name"),
		clikit.OutputFileFlag("save-to", "Write response to file"),
		clikit.Prepare(func(_ context.Context, inv *clikit.Invocation, req *iamv1.CreateTenantRequest) error {
			capturedFile = inv.String("save-to")
			if req.GetSlug() == "" {
				req.Slug = strings.ToLower(req.GetDisplayName())
			}
			return nil
		}),
	)
	app.Root.Add(cmd)

	// Dry-run validates, runs Prepare, skips client & RPC, and prints DryRunResult JSON.
	if err := app.Execute(t.Context(), []string{"create", "Acme", "--save-to", "/tmp/out.json", "--dry-run", "--json"}); err != nil {
		t.Fatalf("dry-run Execute: %v", err)
	}
	if called {
		t.Fatal("expected --dry-run to skip client constructor and RPC call")
	}
	if capturedFile != "/tmp/out.json" {
		t.Fatalf("capturedFile = %q, want /tmp/out.json", capturedFile)
	}
	var dr clikit.DryRunResult
	if err := json.Unmarshal(stdout.Bytes(), &dr); err != nil {
		t.Fatalf("unmarshal DryRunResult: %v\n%s", err, stdout.String())
	}
	if !dr.DryRun || dr.Command != "sample create" {
		t.Fatalf("unexpected DryRunResult: %+v", dr)
	}
	var reqMap map[string]any
	if err := json.Unmarshal(dr.Request, &reqMap); err != nil {
		t.Fatalf("unmarshal dry-run request: %v", err)
	}
	if reqMap["display_name"] != "Acme" || reqMap["slug"] != "acme" {
		t.Fatalf("unexpected dry-run request payload: %+v", reqMap)
	}

	// Dry-run still enforces Require fields.
	if err := app.Execute(t.Context(), []string{"create", "--dry-run"}); clikit.ExitCode(err) != clikit.ExitUsage {
		t.Fatalf("expected ExitUsage when required field missing under --dry-run, got %v", err)
	}

	// Real call executes client + method.
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"create", "Beta"}); err != nil {
		t.Fatalf("real Execute: %v", err)
	}
	if !called || gotReq.GetDisplayName() != "Beta" || gotReq.GetSlug() != "beta" {
		t.Fatalf("unexpected real RPC call: called=%v req=%+v", called, gotReq)
	}
}

func TestUnaryAutoIdempotencyKeyAndReadOnlyNoDryRun(t *testing.T) {
	t.Parallel()

	// Verify ReadOnly suppresses automatic --dry-run unless SupportsDryRun is set.
	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	fakeList := func(_ struct{}, _ context.Context, _ *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
		return &iamv1.ListTenantMembersResponse{}, nil
	}
	roCmd := clikit.Unary("list", "List", fakeClient, fakeList, clikit.Annotate(clikit.Annotations{ReadOnly: true}))
	for _, f := range roCmd.Flags {
		if f.Name == "dry-run" {
			t.Fatal("expected ReadOnly Unary command not to expose --dry-run")
		}
	}

	// Verify AutoIdempotencyKey populates unset idempotency_key and preserves explicit values.
	var gotKeys []string
	fakeApply := func(_ struct{}, _ context.Context, req *idempotentReq) (*iamv1.CreateTenantResponse, error) {
		gotKeys = append(gotKeys, req.getField("idempotency_key"))
		return &iamv1.CreateTenantResponse{}, nil
	}
	var buf bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &buf
	app.Stderr = io.Discard
	app.Root.Add(clikit.Unary(
		"apply",
		"Apply mutation",
		fakeClient,
		fakeApply,
		clikit.Args("label"),
		clikit.AutoIdempotencyKey("apply"),
		clikit.Default("label", "fallback"),
	))
	if err := app.Execute(t.Context(), []string{"apply", "job-1"}); err != nil {
		t.Fatalf("apply Execute: %v", err)
	}
	if len(gotKeys) != 1 || !strings.HasPrefix(gotKeys[0], "apply_") || len(gotKeys[0]) != len("apply_")+32 {
		t.Fatalf("expected auto-generated idempotency_key, got %v", gotKeys)
	}
	if err := app.Execute(t.Context(), []string{"apply", "job-2", "--idempotency-key", "explicit_key_1"}); err != nil {
		t.Fatalf("apply explicit Execute: %v", err)
	}
	if len(gotKeys) != 2 || gotKeys[1] != "explicit_key_1" {
		t.Fatalf("expected explicit idempotency_key preserved, got %v", gotKeys)
	}

	// Verify --data @file and --data - work cleanly with Unary.
	dataFile := filepath.Join(t.TempDir(), "req.json")
	if err := os.WriteFile(dataFile, []byte(`{"label":"from-file","idempotency_key":"file_key"}`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := app.Execute(t.Context(), []string{"apply", "job-3", "--data", "@" + dataFile}); err != nil {
		t.Fatalf("apply --data @file: %v", err)
	}
	if len(gotKeys) != 3 || gotKeys[2] != "file_key" {
		t.Fatalf("expected --data @file idempotency_key, got %v", gotKeys)
	}
}

func TestUnaryPaginationMaxItemsAndTrueJSONLStreaming(t *testing.T) {
	t.Parallel()

	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }

	// 1. Test --all with natural completion (clears tokens), --cursor, and --max-items truncation.
	var seenTokens []string
	var seenPageSize int32
	fakeMethod := func(_ struct{}, _ context.Context, req *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
		seenTokens = append(seenTokens, req.GetPageToken())
		seenPageSize = req.GetPageSize()
		switch req.GetPageToken() {
		case "":
			return &iamv1.ListTenantMembersResponse{
				Items: []*iamv1.TenantMember{
					{UserId: "u_1", Email: "a@example.test", Role: "OWNER", JoinedAt: timestamppb.Now()},
					{UserId: "u_2", Email: "b@example.test", Role: "MEMBER", JoinedAt: timestamppb.Now()},
				},
				NextPageToken: "cur_2",
			}, nil
		case "cur_2":
			return &iamv1.ListTenantMembersResponse{
				Items: []*iamv1.TenantMember{
					{UserId: "u_3", Email: "c@example.test", Role: "MEMBER", JoinedAt: timestamppb.Now()},
					{UserId: "u_4", Email: "d@example.test", Role: "MEMBER", JoinedAt: timestamppb.Now()},
				},
				NextPageToken: "cur_3",
				PrevPageToken: "cur_1",
			}, nil
		default:
			return &iamv1.ListTenantMembersResponse{
				Items: []*iamv1.TenantMember{
					{UserId: "u_5", Email: "e@example.test", Role: "MEMBER", JoinedAt: timestamppb.Now()},
				},
				PrevPageToken: "cur_2",
			}, nil
		}
	}

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Root.Add(clikit.Unary("members", "List members", fakeClient, fakeMethod, clikit.Annotate(clikit.Annotations{ReadOnly: true})))

	// Full --all clears tokens and merges all 5 items.
	if err := app.Execute(t.Context(), []string{"members", "--page-size", "2", "--all", "--json"}); err != nil {
		t.Fatalf("--all Execute: %v", err)
	}
	if seenPageSize != 2 || len(seenTokens) != 3 {
		t.Fatalf("expected 3 pages, got size=%d tokens=%v", seenPageSize, seenTokens)
	}
	if strings.Contains(stdout.String(), "cur_2") || strings.Contains(stdout.String(), "cur_3") {
		t.Fatalf("expected completed --all to clear page tokens:\n%s", stdout.String())
	}

	// --all --max-items 3 stops after page 2, truncates to 3 items, retains next_page_token, sets truncated=true.
	stdout.Reset()
	stderr.Reset()
	seenTokens = nil
	if err := app.Execute(t.Context(), []string{"members", "--all", "--max-items", "3", "--json", "--fields", "user_id,email"}); err != nil {
		t.Fatalf("--max-items Execute: %v", err)
	}
	if len(seenTokens) != 2 {
		t.Fatalf("expected --max-items 3 to stop after 2 pages without fetching page 3, got tokens=%v", seenTokens)
	}
	var truncOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &truncOut); err != nil {
		t.Fatalf("unmarshal truncated json: %v\n%s", err, stdout.String())
	}
	items, _ := truncOut["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 items after truncation, got %d: %v", len(items), items)
	}
	if truncOut["truncated"] != true || truncOut["next_page_token"] != "cur_3" {
		t.Fatalf("expected truncated=true and retained next_page_token=cur_3, got %+v", truncOut)
	}

	// 2. Prove TRUE streaming in JSONL + --all: page 1 lines MUST already be written to stdout
	// BEFORE page 2's RPC handler returns!
	var streamBuf bytes.Buffer
	streamApp := clikit.NewApp("sample", "sample")
	streamApp.Stdout = &streamBuf
	streamApp.Stderr = io.Discard
	page2SawPage1OnStdout := false
	streamMethod := func(_ struct{}, _ context.Context, req *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
		if req.GetPageToken() == "" {
			return &iamv1.ListTenantMembersResponse{
				Items: []*iamv1.TenantMember{
					{UserId: "u_stream_1", Email: "s1@example.test"},
				},
				NextPageToken: "p2",
			}, nil
		}
		// At the moment page 2 is requested, page 1 MUST already have been flushed to stdout!
		page2SawPage1OnStdout = strings.Contains(streamBuf.String(), "u_stream_1")
		return &iamv1.ListTenantMembersResponse{
			Items: []*iamv1.TenantMember{
				{UserId: "u_stream_2", Email: "s2@example.test"},
			},
		}, nil
	}
	streamApp.Root.Add(clikit.Unary("stream", "Stream members", fakeClient, streamMethod, clikit.Annotate(clikit.Annotations{ReadOnly: true})))

	if err := streamApp.Execute(t.Context(), []string{"stream", "--all", "-o", "jsonl", "--fields", "user_id"}); err != nil {
		t.Fatalf("stream Execute: %v", err)
	}
	if !page2SawPage1OnStdout {
		t.Fatal("expected page 1 NDJSON line to be streamed to stdout before page 2 RPC was invoked")
	}
	lines := strings.Split(strings.TrimSuffix(streamBuf.String(), "\n"), "\n")
	if len(lines) != 2 || lines[0] != `{"user_id":"u_stream_1"}` || lines[1] != `{"user_id":"u_stream_2"}` {
		t.Fatalf("unexpected streamed jsonl output: %v", lines)
	}
}

func TestUnaryMaxItemsResume(t *testing.T) {
	t.Parallel()

	members := []*iamv1.TenantMember{{UserId: "A"}, {UserId: "B"}, {UserId: "C"}, {UserId: "D"}, {UserId: "E"}}
	client := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	var pageSizes []int32
	// Like the server, anchor the cursor to the last member returned by the RPC.
	list := func(_ struct{}, _ context.Context, req *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
		pageSizes = append(pageSizes, req.GetPageSize())
		start := 0
		if token := req.GetPageToken(); token != "" {
			start = slices.IndexFunc(members, func(m *iamv1.TenantMember) bool { return m.GetUserId() == token }) + 1
			if start == 0 {
				return nil, fmt.Errorf("unexpected cursor %q", token)
			}
		}
		end := len(members)
		if size := int(req.GetPageSize()); size > 0 {
			end = min(start+size, end)
		}
		page := &iamv1.ListTenantMembersResponse{Items: members[start:end]}
		if end < len(members) {
			page.NextPageToken = members[end-1].GetUserId()
		}
		return page, nil
	}

	for _, tc := range []struct {
		name, format string
		args         []string
		wantSizes    []int32
	}{
		{"single page", "json", []string{"--page-size", "5"}, []int32{3}},
		{"server default", "json", []string{"--all"}, []int32{3}},
		{"buffered", "json", []string{"--page-size", "2", "--all"}, []int32{2, 1}},
		{"streaming", "jsonl", []string{"--page-size", "2", "--all"}, []int32{2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pageSizes = nil
			var stdout, stderr bytes.Buffer
			app := clikit.NewApp("sample", "sample")
			app.Stdout, app.Stderr = &stdout, &stderr
			app.Root.Add(clikit.Unary("members", "List members", client, list))
			args := append([]string{"members", "--max-items", "3", "-o", tc.format}, tc.args...)
			if err := app.Execute(t.Context(), args); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(pageSizes, tc.wantSizes) {
				t.Fatalf("page sizes = %v, want %v", pageSizes, tc.wantSizes)
			}

			var token string
			if tc.format == "jsonl" {
				_, hint, _ := strings.Cut(stderr.String(), `--page-token "`)
				token, _, _ = strings.Cut(hint, `"`)
				if stdout.String() != `{"user_id":"A"}
{"user_id":"B"}
{"user_id":"C"}
` {
					t.Fatalf("expected A through C with a continuation after C, got %s / %s", stdout.String(), stderr.String())
				}
			} else {
				var out struct {
					Items []struct {
						ID string `json:"user_id"`
					} `json:"items"`
					Next      string `json:"next_page_token"`
					Truncated bool   `json:"truncated"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				token = out.Next
				if !out.Truncated || len(out.Items) != 3 || out.Items[0].ID+out.Items[1].ID+out.Items[2].ID != "ABC" {
					t.Fatalf("expected three members with a continuation after C, got %+v", out)
				}
			}

			if token != "C" {
				t.Fatalf("continuation cursor = %q, want C", token)
			}

			stdout.Reset()
			stderr.Reset()
			if err := app.Execute(t.Context(), []string{"members", "--all", "--page-token", token, "--max-items", "2", "-o", "jsonl"}); err != nil {
				t.Fatal(err)
			}
			if stdout.String() != `{"user_id":"D"}
{"user_id":"E"}
` || stderr.Len() != 0 {
				t.Fatalf("expected D and E with no truncation warning, got %s / %s", stdout.String(), stderr.String())
			}
		})
	}
}

func TestUnaryConcurrentExecutionRaceSafe(t *testing.T) {
	t.Parallel()

	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	var mu sync.Mutex
	seen := make(map[string]string)
	fakeCreate := func(_ struct{}, _ context.Context, req *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
		mu.Lock()
		seen[req.GetDisplayName()] = req.GetSlug()
		mu.Unlock()
		return &iamv1.CreateTenantResponse{}, nil
	}

	app := clikit.NewApp("sample", "sample")
	app.Stdout = io.Discard
	app.Stderr = io.Discard
	app.Root.Add(clikit.Unary(
		"create",
		"Create team",
		fakeClient,
		fakeCreate,
		clikit.Args("display_name"),
	))

	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := fmt.Sprintf("Team%02d", idx)
			slug := fmt.Sprintf("slug-%02d", idx)
			if err := app.Execute(t.Context(), []string{"create", name, "--slug", slug, "--json"}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Unary Execute failed: %v", err)
	}
	if len(seen) != workers {
		t.Fatalf("seen %d teams, want %d", len(seen), workers)
	}
	for i := range workers {
		name := fmt.Sprintf("Team%02d", i)
		want := fmt.Sprintf("slug-%02d", i)
		if seen[name] != want {
			t.Fatalf("team %s got slug %q, want %q", name, seen[name], want)
		}
	}
}

func TestUnaryProtoEnumSchemaCompatibilityAndNonStringMaps(t *testing.T) {
	t.Parallel()

	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	var lastReq *enumAndMapReq
	fakeCall := func(_ struct{}, _ context.Context, req *enumAndMapReq) (*iamv1.CreateTenantResponse, error) {
		lastReq = req
		return &iamv1.CreateTenantResponse{}, nil
	}

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Root.Add(clikit.Unary(
		"configure",
		"Configure enum and typed maps",
		fakeClient,
		fakeCall,
		clikit.OptionalArgs("tier"),
	))

	// 1. --describe emits canonical protojson enum names in request_schema and short names in CLI flag spec.
	if err := app.Execute(t.Context(), []string{"configure", "--describe"}); err != nil {
		t.Fatalf("--describe: %v", err)
	}
	var doc clikit.CommandSchema
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal CommandSchema: %v\n%s", err, stdout.String())
	}
	reqEnum := doc.RequestSchema.Properties["tier"].Enum
	if len(reqEnum) != 2 || reqEnum[0] != "SAMPLE_TIER_DIGEST_OPT_OUT" || reqEnum[1] != "SAMPLE_TIER_SERVICE_MANDATORY" {
		t.Fatalf("request_schema enum = %v, want canonical protojson names", reqEnum)
	}
	cliEnum := doc.Properties["tier"].Enum
	if len(cliEnum) != 2 || cliEnum[0] != "digest_opt_out" || cliEnum[1] != "service_mandatory" {
		t.Fatalf("cli flag enum = %v, want short names", cliEnum)
	}

	// 2. CLI accepts short name, hyphenated short name, canonical full name, and enum number via flag & positional arg.
	tierCases := []struct {
		args []string
		want protoreflect.EnumNumber
	}{
		{[]string{"configure", "--tier", "digest_opt_out"}, 1},
		{[]string{"configure", "--tier", "digest-opt-out"}, 1},
		{[]string{"configure", "--tier", "SAMPLE_TIER_DIGEST_OPT_OUT"}, 1},
		{[]string{"configure", "--tier", "2"}, 2},
		{[]string{"configure", "SAMPLE_TIER_SERVICE_MANDATORY"}, 2},
		{[]string{"configure", "1"}, 1},
		{[]string{"configure", "--data", `{"tier":"SAMPLE_TIER_SERVICE_MANDATORY"}`}, 2},
	}
	for _, tc := range tierCases {
		stdout.Reset()
		stderr.Reset()
		lastReq = nil
		if err := app.Execute(t.Context(), tc.args); err != nil {
			t.Fatalf("Execute(%v) unexpected error: %v", tc.args, err)
		}
		got := lastReq.ProtoReflect().Get(enumAndMapReqDesc.Fields().ByName("tier")).Enum()
		if got != tc.want {
			t.Fatalf("Execute(%v) tier = %d, want %d", tc.args, got, tc.want)
		}
	}

	// 3. Invalid enum value fails with ExitUsage and suggestion hint.
	stderr.Reset()
	code := app.Run(t.Context(), []string{"configure", "--tier", "digest_opt_ou", "--json"})
	if code != clikit.ExitUsage || !strings.Contains(stderr.String(), `did you mean \"digest_opt_out\"?`) {
		t.Fatalf("expected ExitUsage with enum typo hint, code=%d stderr=%s", code, stderr.String())
	}

	// 4. Non-string proto maps (map<string, bool>, map<string, int32>) parse without panic.
	stdout.Reset()
	lastReq = nil
	if err := app.Execute(t.Context(), []string{"configure", "--flags", "a=true,b=off", "--counts", "x=42", "--counts", "y=-7"}); err != nil {
		t.Fatalf("Execute typed maps: %v", err)
	}
	flagsMap := lastReq.ProtoReflect().Get(enumAndMapReqDesc.Fields().ByName("flags")).Map()
	if !flagsMap.Get(protoreflect.ValueOfString("a").MapKey()).Bool() || flagsMap.Get(protoreflect.ValueOfString("b").MapKey()).Bool() {
		t.Fatalf("unexpected bool map values")
	}
	countsMap := lastReq.ProtoReflect().Get(enumAndMapReqDesc.Fields().ByName("counts")).Map()
	if countsMap.Get(protoreflect.ValueOfString("x").MapKey()).Int() != 42 || countsMap.Get(protoreflect.ValueOfString("y").MapKey()).Int() != -7 {
		t.Fatalf("unexpected int32 map values")
	}

	// Invalid typed map value returns ExitUsage instead of panicking.
	if err := app.Execute(t.Context(), []string{"configure", "--counts", "x=notanint"}); clikit.ExitCode(err) != clikit.ExitUsage {
		t.Fatalf("expected ExitUsage for invalid int32 map value, got %v", err)
	}
}

func TestAuditFixesNoInputEnvOmitZeroAndEmptyTableFilter(t *testing.T) {
	t.Parallel()

	// 1. NoInputEnv accepts yes/y/on/no/n/off without crashing with exit 64.
	for _, tc := range []struct {
		envVal  string
		wantSet bool
	}{
		{"yes", true},
		{"on", true},
		{"y", true},
		{"no", false},
		{"off", false},
		{"n", false},
	} {
		var gotBool bool
		app := clikit.NewApp("sample", "sample")
		app.NoInputEnv = "SAMPLE_NO_INPUT"
		app.Stdout = io.Discard
		app.Stderr = io.Discard
		app.Getenv = func(k string) string {
			if k == "SAMPLE_NO_INPUT" {
				return tc.envVal
			}
			return ""
		}
		app.Root.Add(&clikit.Command{
			Name:  "ok",
			Short: "Ok",
			Run: func(_ context.Context, inv *clikit.Invocation) error {
				gotBool = inv.Bool("no-input")
				return nil
			},
		})
		if err := app.Execute(t.Context(), []string{"ok"}); err != nil {
			t.Fatalf("SAMPLE_NO_INPUT=%q failed: %v", tc.envVal, err)
		}
		if gotBool != tc.wantSet {
			t.Fatalf("SAMPLE_NO_INPUT=%q -> inv.Bool(no-input) = %v, want %v", tc.envVal, gotBool, tc.wantSet)
		}
	}

	// 2. encoding/json/v2 omitzero omits false/0 metadata in ErrorReport, SchemaIndex, and CommandSchema.
	var errBuf bytes.Buffer
	clikit.WriteError(&errBuf, clikit.Usagef("bad"), clikit.ResponseMeta{}, clikit.FormatJSON)
	if strings.Contains(errBuf.String(), `"retryable"`) || strings.Contains(errBuf.String(), `"retry_after_ms"`) {
		t.Fatalf("ErrorReport should omit zero retryable/retry_after_ms:\n%s", errBuf.String())
	}

	var schemaBuf bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdout = &schemaBuf
	app.Stderr = io.Discard
	app.Root.Add(&clikit.Command{
		Name:        "ping",
		Short:       "Ping",
		Annotations: clikit.Annotations{ReadOnly: true},
		Flags:       []clikit.FlagSpec{{Name: "quiet", Type: clikit.FlagBool}},
		Run:         func(context.Context, *clikit.Invocation) error { return nil },
	})
	if err := app.Execute(t.Context(), []string{"schema", "--compact"}); err != nil {
		t.Fatalf("schema: %v", err)
	}
	for _, noise := range []string{`"is_group":false`, `"destructive":false`, `"interactive":false`, `"requires_auth":false`} {
		if strings.Contains(schemaBuf.String(), noise) {
			t.Fatalf("SchemaIndex should omit %s:\n%s", noise, schemaBuf.String())
		}
	}

	schemaBuf.Reset()
	if err := app.Execute(t.Context(), []string{"ping", "--describe", "--compact"}); err != nil {
		t.Fatalf("--describe: %v", err)
	}
	for _, noise := range []string{`"required":false`, `"repeatable":false`, `"hidden":false`, `"variadic":false`} {
		if strings.Contains(schemaBuf.String(), noise) {
			t.Fatalf("CommandSchema should omit %s:\n%s", noise, schemaBuf.String())
		}
	}

	// 3. --fields matching zero columns on *Table renders "(no results)" instead of blank lines.
	tbl := &clikit.Table{
		Columns: []string{"id", "name"},
		Rows: [][]string{
			{"1", "Alice"},
			{"2", "Bob"},
		},
	}
	var tblBuf bytes.Buffer
	if err := (&clikit.Printer{W: &tblBuf, Format: clikit.FormatTable, Fields: []string{"nonexistent"}}).Print(tbl); err != nil {
		t.Fatalf("Print unmatched filtered table: %v", err)
	}
	if tblBuf.String() != "(no results)\n" {
		t.Fatalf("unmatched filtered table output = %q, want \"(no results)\\n\"", tblBuf.String())
	}
}
