package policy_test

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/policy"
)

func TestOSSProtoPaginationAndAuthContracts(t *testing.T) {
	t.Parallel()

	var ossFiles []protoreflect.FileDescriptor
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if strings.HasPrefix(fd.Path(), "memoh/") {
			ossFiles = append(ossFiles, fd)
		}
		return true
	})

	for _, v := range policy.CheckProtoFilesRegistered([]string{"../../api/proto", "../../api/proto-internal"}, ossFiles) {
		t.Error(v)
	}
	for _, v := range policy.CheckProtoAuthDescriptors(ossFiles...) {
		t.Error(v)
	}

	opts := policy.PaginationContractOptions{
		BoundedListProcedures: map[string]bool{
			"/memoh.agentsession.v1.McpService/ListMcpServers":          true,
			"/memoh.iam.v1.AccountService/ListPasskeys":                 true,
			"/memoh.iam.v1.AccountService/ListOAuthIdentities":          true,
			"/memoh.workspace.v1.WorkspaceService/ListWorkspaceScripts": true,
		},
		RequireAllAllowlistedPresent: true,
	}
	for _, v := range policy.CheckProtoPaginationDescriptors(opts, ossFiles...) {
		t.Error(v)
	}
}

func TestProtoPaginationContractFixtures(t *testing.T) {
	t.Parallel()

	commonFile, err := protoregistry.GlobalFiles.FindFileByPath("memoh/common/v1/pagination.proto")
	if err != nil {
		t.Fatalf("find memoh/common/v1/pagination.proto: %v", err)
	}
	deps := new(protoregistry.Files)
	if regErr := deps.RegisterFile(commonFile); regErr != nil {
		t.Fatalf("register pagination.proto: %v", regErr)
	}

	buildFile := func(t *testing.T, fdp *descriptorpb.FileDescriptorProto) protoreflect.FileDescriptor {
		t.Helper()
		fd, buildErr := protodesc.NewFile(fdp, deps)
		if buildErr != nil {
			t.Fatalf("protodesc.NewFile: %v", buildErr)
		}
		return fd
	}

	t.Run("accepts_valid_keyset_sortable_bounded_and_preview_handoff", func(t *testing.T) {
		t.Parallel()

		fd := buildFile(t, &descriptorpb.FileDescriptorProto{
			Name:       new("memoh/demo/v1/demo.proto"),
			Package:    new("memoh.demo.v1"),
			Syntax:     new("proto3"),
			Dependency: []string{"memoh/common/v1/pagination.proto"},
			EnumType: []*descriptorpb.EnumDescriptorProto{{
				Name: new("ItemSortField"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: new("ITEM_SORT_FIELD_UNSPECIFIED"), Number: new(int32(0))},
					{Name: new("ITEM_SORT_FIELD_CREATED_AT"), Number: new(int32(1))},
				},
			}},
			MessageType: []*descriptorpb.DescriptorProto{
				{Name: new("Item")},
				{
					Name: new("ListItemsRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_size", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_field", 3, descriptorpb.FieldDescriptorProto_TYPE_ENUM, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ".memoh.demo.v1.ItemSortField"),
						fieldProto("sort_direction", 4, descriptorpb.FieldDescriptorProto_TYPE_ENUM, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ".memoh.common.v1.SortDirection"),
					},
				},
				{
					Name: new("ListItemsResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
						fieldProto("next_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("prev_page_token", 3, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{Name: new("ListFixedRequest")},
				{
					Name: new("ListFixedResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
					},
				},
				{
					Name: new("PreviewItemsRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_size", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("PreviewItemsResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("sample_items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
						fieldProto("next_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
			},
			Service: []*descriptorpb.ServiceDescriptorProto{{
				Name: new("DemoService"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{Name: new("ListItems"), InputType: new(".memoh.demo.v1.ListItemsRequest"), OutputType: new(".memoh.demo.v1.ListItemsResponse")},
					{Name: new("ListFixed"), InputType: new(".memoh.demo.v1.ListFixedRequest"), OutputType: new(".memoh.demo.v1.ListFixedResponse")},
					{Name: new("PreviewItems"), InputType: new(".memoh.demo.v1.PreviewItemsRequest"), OutputType: new(".memoh.demo.v1.PreviewItemsResponse")},
				},
			}},
		})

		opts := policy.PaginationContractOptions{
			BoundedListProcedures:        map[string]bool{"/memoh.demo.v1.DemoService/ListFixed": true},
			PreviewHandoffProcedures:     map[string]bool{"/memoh.demo.v1.DemoService/PreviewItems": true},
			RequireAllAllowlistedPresent: true,
		}
		if violations := policy.CheckProtoPaginationDescriptors(opts, fd); len(violations) != 0 {
			t.Fatalf("expected 0 violations, got %v", violations)
		}
	})

	t.Run("rejects_legacy_fields_unpaired_sort_reserved_and_bounded_leaks", func(t *testing.T) {
		t.Parallel()

		fd := buildFile(t, &descriptorpb.FileDescriptorProto{
			Name:    new("memoh/demo/v1/bad.proto"),
			Package: new("memoh.demo.v1"),
			Syntax:  new("proto3"),
			MessageType: []*descriptorpb.DescriptorProto{
				{Name: new("Item")},
				{
					Name: new("ListBadRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("limit", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_by", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_dir", 3, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("offset", 4, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_field", 5, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
					ReservedRange: []*descriptorpb.DescriptorProto_ReservedRange{{Start: new(int32(9)), End: new(int32(10))}},
				},
				{
					Name: new("ListBadResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
						fieldProto("next_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("total_count", 3, descriptorpb.FieldDescriptorProto_TYPE_INT64, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("ListBoundedBadRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_size", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("ListBoundedBadResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
						fieldProto("next_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("PreviewUnregisteredRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_limit", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("PreviewUnregisteredResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("next_page_token", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
			},
			Service: []*descriptorpb.ServiceDescriptorProto{{
				Name: new("BadService"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{Name: new("ListBad"), InputType: new(".memoh.demo.v1.ListBadRequest"), OutputType: new(".memoh.demo.v1.ListBadResponse")},
					{Name: new("ListBoundedBad"), InputType: new(".memoh.demo.v1.ListBoundedBadRequest"), OutputType: new(".memoh.demo.v1.ListBoundedBadResponse")},
					{Name: new("PreviewUnregistered"), InputType: new(".memoh.demo.v1.PreviewUnregisteredRequest"), OutputType: new(".memoh.demo.v1.PreviewUnregisteredResponse")},
				},
			}},
		})

		opts := policy.PaginationContractOptions{
			BoundedListProcedures: map[string]bool{
				"/memoh.demo.v1.BadService/ListBoundedBad": true,
				"/memoh.demo.v1.BadService/ListGhost":      true,
			},
			RequireAllAllowlistedPresent: true,
		}
		violations := policy.CheckProtoPaginationDescriptors(opts, fd)
		wantSubstrings := []string{
			"must not declare reserved",
			`missing required int32 field "page_size"`,
			`missing required string field "page_token"`,
			`forbidden pagination field "limit"`,
			`forbidden pagination field "sort_by"`,
			`forbidden pagination field "sort_dir"`,
			`forbidden pagination field "offset"`,
			"must declare both sort_field and sort_direction together",
			`missing required string field "prev_page_token"`,
			`forbidden pagination field "total_count"`,
			`ListBoundedBad request message ListBoundedBadRequest must not declare forbidden pagination field "page_size"`,
			`ListBoundedBad response message ListBoundedBadResponse must not declare forbidden pagination field "next_page_token"`,
			`PreviewUnregistered request must not declare pagination field "page_limit"`,
			`PreviewUnregistered response must not declare pagination field "next_page_token"`,
			`stale BoundedListProcedures entry "/memoh.demo.v1.BadService/ListGhost"`,
		}
		for _, want := range wantSubstrings {
			if !slices.ContainsFunc(violations, func(v policy.Violation) bool { return strings.Contains(v.Message, want) }) {
				t.Errorf("expected violation containing %q, got:\n%v", want, violations)
			}
		}
	})

	t.Run("rejects_preview_prev_token_degenerate_sort_enum_and_non_list_leaks", func(t *testing.T) {
		t.Parallel()

		fd := buildFile(t, &descriptorpb.FileDescriptorProto{
			Name:       new("memoh/demo/v1/edge_bad.proto"),
			Package:    new("memoh.demo.v1"),
			Syntax:     new("proto3"),
			Dependency: []string{"memoh/common/v1/pagination.proto"},
			EnumType: []*descriptorpb.EnumDescriptorProto{{
				Name: new("EmptySortField"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: new("EMPTY_SORT_FIELD_UNSPECIFIED"), Number: new(int32(0))},
				},
				ReservedRange: []*descriptorpb.EnumDescriptorProto_EnumReservedRange{{Start: new(int32(2)), End: new(int32(2))}},
			}},
			MessageType: []*descriptorpb.DescriptorProto{
				{Name: new("Item")},
				{
					Name: new("ListDegenerateRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_size", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_field", 3, descriptorpb.FieldDescriptorProto_TYPE_ENUM, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ".memoh.demo.v1.EmptySortField"),
						fieldProto("sort_direction", 4, descriptorpb.FieldDescriptorProto_TYPE_ENUM, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ".memoh.common.v1.SortDirection"),
					},
				},
				{
					Name: new("ListDegenerateResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("items", 1, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, ".memoh.demo.v1.Item"),
						fieldProto("next_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("prev_page_token", 3, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("PreviewWithPrevRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("page_size", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("PreviewWithPrevResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("next_page_token", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("prev_page_token", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("SearchItemsRequest"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("offset", 1, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_by", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_dir", 3, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("sort_order", 4, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("order_by", 5, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
				{
					Name: new("SearchItemsResponse"),
					Field: []*descriptorpb.FieldDescriptorProto{
						fieldProto("next_cursor", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("prev_cursor", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("total_pages", 3, descriptorpb.FieldDescriptorProto_TYPE_INT32, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
						fieldProto("has_more", 4, descriptorpb.FieldDescriptorProto_TYPE_BOOL, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, ""),
					},
				},
			},
			Service: []*descriptorpb.ServiceDescriptorProto{{
				Name: new("EdgeBadService"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{Name: new("ListDegenerate"), InputType: new(".memoh.demo.v1.ListDegenerateRequest"), OutputType: new(".memoh.demo.v1.ListDegenerateResponse")},
					{Name: new("PreviewWithPrev"), InputType: new(".memoh.demo.v1.PreviewWithPrevRequest"), OutputType: new(".memoh.demo.v1.PreviewWithPrevResponse")},
					{Name: new("SearchItems"), InputType: new(".memoh.demo.v1.SearchItemsRequest"), OutputType: new(".memoh.demo.v1.SearchItemsResponse")},
				},
			}},
		})

		opts := policy.PaginationContractOptions{
			PreviewHandoffProcedures: map[string]bool{
				"/memoh.demo.v1.EdgeBadService/PreviewWithPrev": true,
			},
			RequireAllAllowlistedPresent: true,
		}
		violations := policy.CheckProtoPaginationDescriptors(opts, fd)
		wantSubstrings := []string{
			`enum "EmptySortField" must define at least one concrete sort value`,
			`enum "EmptySortField" must not declare reserved values or names`,
			`PreviewWithPrev response message PreviewWithPrevResponse must not declare forbidden pagination field "prev_page_token"`,
			`SearchItems request must not declare pagination field "offset"`,
			`SearchItems request must not declare pagination field "sort_by"`,
			`SearchItems request must not declare pagination field "sort_dir"`,
			`SearchItems request must not declare pagination field "sort_order"`,
			`SearchItems request must not declare pagination field "order_by"`,
			`SearchItems response must not declare pagination field "next_cursor"`,
			`SearchItems response must not declare pagination field "prev_cursor"`,
			`SearchItems response must not declare pagination field "total_pages"`,
			`SearchItems response must not declare pagination field "has_more"`,
		}
		for _, want := range wantSubstrings {
			if !slices.ContainsFunc(violations, func(v policy.Violation) bool { return strings.Contains(v.Message, want) }) {
				t.Errorf("expected violation containing %q, got:\n%v", want, violations)
			}
		}
	})
}

func fieldProto(
	name string,
	num int32,
	typ descriptorpb.FieldDescriptorProto_Type,
	label descriptorpb.FieldDescriptorProto_Label,
	typeName string,
) *descriptorpb.FieldDescriptorProto {
	fp := &descriptorpb.FieldDescriptorProto{
		Name:   new(name),
		Number: new(num),
		Type:   typ.Enum(),
		Label:  label.Enum(),
	}
	if typeName != "" {
		fp.TypeName = new(typeName)
	}
	return fp
}
