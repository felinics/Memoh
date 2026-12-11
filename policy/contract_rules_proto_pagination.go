package policy

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	ruleProtoPaginationContract = "rule_proto_pagination_contract"

	protoFieldItems         = "items"
	protoFieldPageSize      = "page_size"
	protoFieldPageLimit     = "page_limit"
	protoFieldPageToken     = "page_token"
	protoFieldNextPageToken = "next_page_token"
	protoFieldPrevPageToken = "prev_page_token" //nolint:gosec // G101: Protobuf pagination field name, not a credential.
	protoFieldSortField     = "sort_field"
	protoFieldSortDirection = "sort_direction"

	protoSortDirectionEnumFullName = "memoh.common.v1.SortDirection"
	protoSortFieldEnumSuffix       = "SortField"
)

var (
	forbiddenKeysetRequestFields = []string{
		"limit",
		protoFieldPageLimit,
		"offset",
		"page",
		"sort_by",
		"sort_dir",
		"sort_order",
		"order_by",
	}

	forbiddenPreviewHandoffRequestFields = slices.Concat(forbiddenKeysetRequestFields, []string{
		protoFieldPageToken,
		protoFieldSortField,
		protoFieldSortDirection,
	})

	forbiddenBoundedRequestFields = slices.Concat(forbiddenPreviewHandoffRequestFields, []string{
		protoFieldPageSize,
	})

	forbiddenKeysetResponseFields = []string{
		"total_count",
		"total_pages",
		"has_more",
		"next_cursor",
		"prev_cursor",
	}

	forbiddenPreviewHandoffResponseFields = slices.Concat([]string{
		protoFieldPrevPageToken,
	}, forbiddenKeysetResponseFields)

	forbiddenBoundedResponseFields = slices.Concat([]string{
		protoFieldNextPageToken,
		protoFieldPrevPageToken,
	}, forbiddenKeysetResponseFields)

	forbiddenNonListRequestFields = []string{
		protoFieldPageToken,
		protoFieldPageLimit,
		"offset",
		"sort_by",
		"sort_dir",
		"sort_order",
		"order_by",
	}

	forbiddenNonListResponseFields = []string{
		protoFieldNextPageToken,
		protoFieldPrevPageToken,
		"next_cursor",
		"prev_cursor",
		"total_pages",
		"has_more",
	}
)

// PaginationContractOptions configures bounded-list and preview-handoff rules
// when auditing compiled Protobuf service descriptors.
type PaginationContractOptions struct {
	// BoundedListProcedures maps canonical full procedure paths ("/<pkg>.<Service>/<Method>")
	// of intentionally bounded List* RPCs that omit pagination/sort fields and return repeated items.
	BoundedListProcedures map[string]bool
	// PreviewHandoffProcedures maps canonical full procedure paths ("/<pkg>.<Service>/<Method>")
	// of preview RPCs that accept int32 page_size and return a handoff next_page_token.
	PreviewHandoffProcedures map[string]bool
	// RequireAllAllowlistedPresent reports a violation for any enabled entry in
	// BoundedListProcedures or PreviewHandoffProcedures not present in the audited descriptors.
	RequireAllAllowlistedPresent bool
}

// CheckProtoPaginationDescriptors validates keyset pagination, typed sort enums,
// bounded-list purity, preview-handoff contracts, and zero reserved field declarations across files.
func CheckProtoPaginationDescriptors(opts PaginationContractOptions, files ...protoreflect.FileDescriptor) []Violation {
	var violations []Violation
	seenProcs := make(map[string]bool)
	for _, fd := range files {
		if fd == nil {
			continue
		}
		services := fd.Services()
		for i := range services.Len() {
			sd := services.Get(i)
			violations = append(violations, checkServicePagination(opts, sd, seenProcs)...)
		}
	}
	if opts.RequireAllAllowlistedPresent {
		violations = append(violations, checkUnusedPaginationAllowlists(opts, seenProcs)...)
	}
	return violations
}

// CheckServiceDescriptorPagination validates pagination contracts on every RPC method in sd.
func CheckServiceDescriptorPagination(opts PaginationContractOptions, sd protoreflect.ServiceDescriptor) []Violation {
	if sd == nil {
		return []Violation{{
			Rule:    ruleProtoPaginationContract,
			Message: "nil ServiceDescriptor",
		}}
	}
	seenProcs := make(map[string]bool)
	violations := checkServicePagination(opts, sd, seenProcs)
	if opts.RequireAllAllowlistedPresent {
		violations = append(violations, checkUnusedPaginationAllowlists(opts, seenProcs)...)
	}
	return violations
}

// CheckProtoFilesRegistered verifies that every .proto file under protoRoots is present
// in registered so newly added services cannot bypass descriptor-based contract checks.
func CheckProtoFilesRegistered(protoRoots []string, registered []protoreflect.FileDescriptor) []Violation {
	regPaths := make(map[string]bool, len(registered))
	for _, fd := range registered {
		if fd != nil && fd.Path() != "" {
			regPaths[fd.Path()] = true
		}
	}
	var violations []Violation
	for idx, root := range protoRoots {
		files, scanViolations := scanProtoSourceRoot(idx, root, ruleProtoPaginationContract)
		violations = append(violations, scanViolations...)
		for _, pf := range files {
			if !regPaths[pf.relPath] {
				violations = append(violations, Violation{
					Rule:    ruleProtoPaginationContract,
					File:    pf.displayPath,
					Message: fmt.Sprintf("proto file %q is not registered in compiled descriptor checks; import its generated Go package in policy tests", pf.relPath),
				})
			}
		}
	}
	return violations
}

func checkServicePagination(opts PaginationContractOptions, sd protoreflect.ServiceDescriptor, seenProcs map[string]bool) []Violation {
	file := protoServiceFile(sd)
	methods := sd.Methods()
	violations := make([]Violation, 0, methods.Len())
	for i := range methods.Len() {
		md := methods.Get(i)
		proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
		seenProcs[proc] = true
		violations = append(violations, checkMethodPagination(opts, file, proc, md)...)
	}
	return violations
}

func checkMethodPagination(opts PaginationContractOptions, file, proc string, md protoreflect.MethodDescriptor) []Violation {
	isList := strings.HasPrefix(string(md.Name()), "List")
	isBounded := opts.BoundedListProcedures[proc]
	isPreview := opts.PreviewHandoffProcedures[proc]
	req := md.Input()
	res := md.Output()

	violations := make([]Violation, 0, 2)
	if isBounded && !isList {
		violations = append(violations, paginationViolation(file, fmt.Sprintf("procedure %s is listed in BoundedListProcedures but does not start with List", proc)))
	}
	if isBounded && isPreview {
		violations = append(violations, paginationViolation(file, fmt.Sprintf("procedure %s cannot be in both BoundedListProcedures and PreviewHandoffProcedures", proc)))
	}

	switch {
	case isPreview:
		violations = append(violations, checkPreviewHandoffMethod(file, proc, req, res)...)
	case isList && isBounded:
		violations = append(violations, checkBoundedListMethod(file, proc, req, res)...)
	case isList:
		violations = append(violations, checkKeysetListMethod(file, proc, req, res)...)
	default:
		violations = append(violations, checkNonListMethodPaginationLeaks(file, proc, req, res)...)
	}
	return violations
}

func checkPreviewHandoffMethod(file, proc string, req, res protoreflect.MessageDescriptor) []Violation {
	violations := make([]Violation, 0, 4)
	violations = append(violations, checkNoReserved(file, proc, "request", req)...)
	violations = append(violations, checkNoReserved(file, proc, "response", res)...)
	violations = append(violations, requireScalarField(file, proc, "request", req, protoFieldPageSize, protoreflect.Int32Kind)...)
	violations = append(violations, forbidFields(file, proc, "request", req, forbiddenPreviewHandoffRequestFields)...)
	violations = append(violations, requireScalarField(file, proc, "response", res, protoFieldNextPageToken, protoreflect.StringKind)...)
	violations = append(violations, forbidFields(file, proc, "response", res, forbiddenPreviewHandoffResponseFields)...)
	return violations
}

func checkBoundedListMethod(file, proc string, req, res protoreflect.MessageDescriptor) []Violation {
	violations := make([]Violation, 0, 4)
	violations = append(violations, checkNoReserved(file, proc, "request", req)...)
	violations = append(violations, checkNoReserved(file, proc, "response", res)...)
	violations = append(violations, forbidFields(file, proc, "request", req, forbiddenBoundedRequestFields)...)
	violations = append(violations, requireRepeatedField(file, proc, "response", res, protoFieldItems)...)
	violations = append(violations, forbidFields(file, proc, "response", res, forbiddenBoundedResponseFields)...)
	return violations
}

func checkKeysetListMethod(file, proc string, req, res protoreflect.MessageDescriptor) []Violation {
	violations := make([]Violation, 0, 6)
	violations = append(violations, checkNoReserved(file, proc, "request", req)...)
	violations = append(violations, checkNoReserved(file, proc, "response", res)...)
	violations = append(violations, requireScalarField(file, proc, "request", req, protoFieldPageSize, protoreflect.Int32Kind)...)
	violations = append(violations, requireScalarField(file, proc, "request", req, protoFieldPageToken, protoreflect.StringKind)...)
	violations = append(violations, forbidFields(file, proc, "request", req, forbiddenKeysetRequestFields)...)
	violations = append(violations, checkKeysetSortFields(file, proc, req)...)
	violations = append(violations, requireRepeatedField(file, proc, "response", res, protoFieldItems)...)
	violations = append(violations, requireScalarField(file, proc, "response", res, protoFieldNextPageToken, protoreflect.StringKind)...)
	violations = append(violations, requireScalarField(file, proc, "response", res, protoFieldPrevPageToken, protoreflect.StringKind)...)
	violations = append(violations, forbidFields(file, proc, "response", res, forbiddenKeysetResponseFields)...)
	return violations
}

func checkNonListMethodPaginationLeaks(file, proc string, req, res protoreflect.MessageDescriptor) []Violation {
	var violations []Violation
	for _, fieldName := range forbiddenNonListRequestFields {
		if req.Fields().ByName(protoreflect.Name(fieldName)) != nil {
			violations = append(violations, paginationViolation(
				file,
				fmt.Sprintf("non-List procedure %s request must not declare pagination field %q unless registered in PreviewHandoffProcedures", proc, fieldName),
			))
		}
	}
	for _, fieldName := range forbiddenNonListResponseFields {
		if res.Fields().ByName(protoreflect.Name(fieldName)) != nil {
			violations = append(violations, paginationViolation(
				file,
				fmt.Sprintf("non-List procedure %s response must not declare pagination field %q unless registered in PreviewHandoffProcedures", proc, fieldName),
			))
		}
	}
	return violations
}

func checkKeysetSortFields(file, proc string, req protoreflect.MessageDescriptor) []Violation {
	sortFieldFD := req.Fields().ByName(protoFieldSortField)
	sortDirFD := req.Fields().ByName(protoFieldSortDirection)
	if sortFieldFD == nil && sortDirFD == nil {
		return nil
	}
	var violations []Violation
	if sortFieldFD == nil || sortDirFD == nil {
		return []Violation{paginationViolation(
			file,
			fmt.Sprintf("procedure %s request must declare both sort_field and sort_direction together", proc),
		)}
	}
	if sortFieldFD.IsList() || sortFieldFD.Kind() != protoreflect.EnumKind {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_field must be a scalar enum ending in %s, got %s", proc, protoSortFieldEnumSuffix, sortFieldFD.Kind()),
		))
	} else {
		violations = append(violations, checkSortFieldEnumDescriptor(file, proc, sortFieldFD.Enum())...)
	}
	if sortDirFD.IsList() || sortDirFD.Kind() != protoreflect.EnumKind || string(sortDirFD.Enum().FullName()) != protoSortDirectionEnumFullName {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_direction must be scalar enum %s", proc, protoSortDirectionEnumFullName),
		))
	}
	return violations
}

func checkSortFieldEnumDescriptor(file, proc string, ed protoreflect.EnumDescriptor) []Violation {
	var violations []Violation
	if !strings.HasSuffix(string(ed.Name()), protoSortFieldEnumSuffix) {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_field enum %q must end with %s", proc, ed.Name(), protoSortFieldEnumSuffix),
		))
	}
	if zeroVal := ed.Values().ByNumber(0); zeroVal == nil || !strings.HasSuffix(string(zeroVal.Name()), "_UNSPECIFIED") {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_field enum %q must define an *_UNSPECIFIED = 0 sentinel", proc, ed.Name()),
		))
	}
	if ed.Values().Len() < 2 {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_field enum %q must define at least one concrete sort value besides *_UNSPECIFIED", proc, ed.Name()),
		))
	}
	if ed.ReservedRanges().Len() > 0 || ed.ReservedNames().Len() > 0 {
		violations = append(violations, paginationViolation(
			file,
			fmt.Sprintf("procedure %s request sort_field enum %q must not declare reserved values or names", proc, ed.Name()),
		))
	}
	return violations
}

func checkNoReserved(file, proc, side string, md protoreflect.MessageDescriptor) []Violation {
	if md.ReservedRanges().Len() == 0 && md.ReservedNames().Len() == 0 {
		return nil
	}
	return []Violation{paginationViolation(
		file,
		fmt.Sprintf("procedure %s %s message %s must not declare reserved field numbers or names", proc, side, md.Name()),
	)}
}

func requireScalarField(file, proc, side string, md protoreflect.MessageDescriptor, name string, wantKind protoreflect.Kind) []Violation {
	fd := md.Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		return []Violation{paginationViolation(
			file,
			fmt.Sprintf("procedure %s %s message %s is missing required %s field %q", proc, side, md.Name(), wantKind, name),
		)}
	}
	if fd.IsList() || fd.IsMap() || fd.Kind() != wantKind {
		return []Violation{paginationViolation(
			file,
			fmt.Sprintf("procedure %s %s message %s field %q must be scalar %s, got %s", proc, side, md.Name(), name, wantKind, fd.Kind()),
		)}
	}
	return nil
}

func requireRepeatedField(file, proc, side string, md protoreflect.MessageDescriptor, name string) []Violation {
	fd := md.Fields().ByName(protoreflect.Name(name))
	if fd == nil || !fd.IsList() {
		return []Violation{paginationViolation(
			file,
			fmt.Sprintf("procedure %s %s message %s must declare repeated field %q", proc, side, md.Name(), name),
		)}
	}
	return nil
}

func forbidFields(file, proc, side string, md protoreflect.MessageDescriptor, forbidden []string) []Violation {
	var violations []Violation
	for _, name := range forbidden {
		if md.Fields().ByName(protoreflect.Name(name)) != nil {
			violations = append(violations, paginationViolation(
				file,
				fmt.Sprintf("procedure %s %s message %s must not declare forbidden pagination field %q", proc, side, md.Name(), name),
			))
		}
	}
	return violations
}

func checkUnusedPaginationAllowlists(opts PaginationContractOptions, seenProcs map[string]bool) []Violation {
	var violations []Violation
	for _, proc := range slices.Sorted(maps.Keys(opts.BoundedListProcedures)) {
		if opts.BoundedListProcedures[proc] && !seenProcs[proc] {
			violations = append(violations, paginationViolation(
				proc,
				fmt.Sprintf("stale BoundedListProcedures entry %q was not found in audited descriptors", proc),
			))
		}
	}
	for _, proc := range slices.Sorted(maps.Keys(opts.PreviewHandoffProcedures)) {
		if opts.PreviewHandoffProcedures[proc] && !seenProcs[proc] {
			violations = append(violations, paginationViolation(
				proc,
				fmt.Sprintf("stale PreviewHandoffProcedures entry %q was not found in audited descriptors", proc),
			))
		}
	}
	return violations
}

func paginationViolation(file, msg string) Violation {
	return Violation{
		Rule:    ruleProtoPaginationContract,
		File:    file,
		Message: msg,
	}
}
