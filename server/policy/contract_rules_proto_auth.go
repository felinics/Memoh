package policy

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	ruleProtoAuthContract     = "rule8_proto_auth_contract"
	reservedAuthenticatedPerm = "authenticated"
)

// CheckProtoAuthDescriptors validates package naming and memoh.common.v1.service_auth /
// 4-axis memoh.common.v1.method_auth annotations across every service and RPC method declared in files.
func CheckProtoAuthDescriptors(files ...protoreflect.FileDescriptor) []Violation {
	var violations []Violation
	for _, fd := range files {
		if fd == nil {
			continue
		}
		violations = append(violations, CheckProtoPackageNaming(fd)...)
		services := fd.Services()
		for i := range services.Len() {
			violations = append(violations, CheckServiceDescriptorAuth(services.Get(i))...)
		}
	}
	return violations
}

// CheckServiceDescriptorAuth validates memoh.common.v1.service_auth and every method's 4-axis
// memoh.common.v1.method_auth rule on sd.
func CheckServiceDescriptorAuth(sd protoreflect.ServiceDescriptor) []Violation {
	if sd == nil {
		return []Violation{{
			Rule:    ruleProtoAuthContract,
			Message: "nil ServiceDescriptor",
		}}
	}
	plane, svcViolations := validateServiceAuthDescriptor(sd)
	if len(svcViolations) > 0 {
		return svcViolations
	}
	return validateServiceMethodsAuth(sd, plane)
}

// CheckServiceAuthForPlane validates sd's memoh.common.v1.service_auth and memoh.common.v1.method_auth
// rules and additionally requires that service_auth.plane matches expectedPlane.
func CheckServiceAuthForPlane(sd protoreflect.ServiceDescriptor, expectedPlane commonv1.Plane) []Violation {
	violations := CheckServiceDescriptorAuth(sd)
	if sd == nil {
		return violations
	}
	if !isValidProtoPlane(expectedPlane) {
		return append(violations, Violation{
			Rule:    ruleProtoAuthContract,
			File:    protoServiceFile(sd),
			Message: fmt.Sprintf("invalid expected plane %v for service %s", expectedPlane, sd.FullName()),
		})
	}
	plane, svcErr := extractProtoServicePlane(sd)
	if len(svcErr) == 0 && plane != expectedPlane {
		violations = append(violations, Violation{
			Rule:    ruleProtoAuthContract,
			File:    protoServiceFile(sd),
			Message: fmt.Sprintf("service %s declares plane %s, expected %s", sd.FullName(), plane, expectedPlane),
		})
	}
	return violations
}

func validateServiceAuthDescriptor(sd protoreflect.ServiceDescriptor) (commonv1.Plane, []Violation) {
	return extractProtoServicePlane(sd)
}

func extractProtoServicePlane(sd protoreflect.ServiceDescriptor) (commonv1.Plane, []Violation) {
	file := protoServiceFile(sd)
	opts := sd.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_ServiceAuth) {
		return commonv1.Plane_PLANE_UNSPECIFIED, []Violation{{
			Rule:    ruleProtoAuthContract,
			File:    file,
			Message: fmt.Sprintf("service %s is missing mandatory (memoh.common.v1.service_auth) option", sd.FullName()),
		}}
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_ServiceAuth).(*commonv1.ServiceAuthRule)
	if !ok || ext == nil {
		return commonv1.Plane_PLANE_UNSPECIFIED, []Violation{{
			Rule:    ruleProtoAuthContract,
			File:    file,
			Message: fmt.Sprintf("service %s has invalid (memoh.common.v1.service_auth) extension", sd.FullName()),
		}}
	}
	plane := ext.GetPlane()
	if !isValidProtoPlane(plane) {
		return plane, []Violation{{
			Rule:    ruleProtoAuthContract,
			File:    file,
			Message: fmt.Sprintf("service %s has invalid plane %v in (memoh.common.v1.service_auth)", sd.FullName(), plane),
		}}
	}
	return plane, nil
}

func validateServiceMethodsAuth(sd protoreflect.ServiceDescriptor, plane commonv1.Plane) []Violation {
	file := protoServiceFile(sd)
	methods := sd.Methods()
	var out []Violation
	for i := range methods.Len() {
		md := methods.Get(i)
		proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
		if msg := validateProtoMethodRule(plane, proc, md); msg != "" {
			out = append(out, Violation{
				Rule:    ruleProtoAuthContract,
				File:    file,
				Message: msg,
			})
		}
	}
	return out
}

func validateProtoMethodRule(plane commonv1.Plane, proc string, md protoreflect.MethodDescriptor) string {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_MethodAuth) {
		return fmt.Sprintf("procedure %s is missing mandatory (memoh.common.v1.method_auth) option", proc)
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_MethodAuth).(*commonv1.MethodAuthRule)
	if !ok || ext == nil {
		return fmt.Sprintf("procedure %s has invalid (memoh.common.v1.method_auth) extension", proc)
	}
	rawPerm := ext.GetPermission()
	if rawPerm != strings.TrimSpace(rawPerm) {
		return fmt.Sprintf("procedure %s permission %q must not have leading or trailing whitespace", proc, rawPerm)
	}
	switch ext.GetAuth() {
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC:
		return validateProtoPublicMethod(plane, proc, ext)
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED:
		return validateProtoRequiredMethod(plane, proc, ext)
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_UNSPECIFIED:
		return fmt.Sprintf("procedure %s has AUTH_REQUIREMENT_UNSPECIFIED in (memoh.common.v1.method_auth)", proc)
	default:
		return fmt.Sprintf("procedure %s has unknown auth requirement %v in (memoh.common.v1.method_auth)", proc, ext.GetAuth())
	}
}

func validateProtoPublicMethod(plane commonv1.Plane, proc string, ext *commonv1.MethodAuthRule) string {
	if plane == commonv1.Plane_PLANE_INTERNAL {
		return fmt.Sprintf("PLANE_INTERNAL procedure %s must not use AUTH_REQUIREMENT_PUBLIC", proc)
	}
	if ext.GetScope() != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Sprintf("AUTH_REQUIREMENT_PUBLIC procedure %s must not set scope (%s)", proc, ext.GetScope())
	}
	if ext.GetAllowMachine() {
		return fmt.Sprintf("AUTH_REQUIREMENT_PUBLIC procedure %s must not set allow_machine=true", proc)
	}
	if ext.GetPermission() != "" {
		return fmt.Sprintf("AUTH_REQUIREMENT_PUBLIC procedure %s must not set permission %q", proc, ext.GetPermission())
	}
	return ""
}

func validateProtoRequiredMethod(plane commonv1.Plane, proc string, ext *commonv1.MethodAuthRule) string {
	switch plane {
	case commonv1.Plane_PLANE_INTERNAL:
		return validateProtoInternalMethod(proc, ext)
	case commonv1.Plane_PLANE_STAFF:
		return validateProtoStaffMethod(proc, ext)
	case commonv1.Plane_PLANE_CUSTOMER:
		return validateProtoCustomerMethod(proc, ext)
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return fmt.Sprintf("procedure %s has PLANE_UNSPECIFIED", proc)
	default:
		return fmt.Sprintf("procedure %s has unsupported plane %v", proc, plane)
	}
}

func validateProtoInternalMethod(proc string, ext *commonv1.MethodAuthRule) string {
	if ext.GetScope() != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Sprintf("PLANE_INTERNAL procedure %s must not set scope (%s)", proc, ext.GetScope())
	}
	if ext.GetAllowMachine() {
		return fmt.Sprintf("PLANE_INTERNAL procedure %s must not set allow_machine=true", proc)
	}
	if ext.GetPermission() != "" {
		return fmt.Sprintf("PLANE_INTERNAL procedure %s must not set permission %q", proc, ext.GetPermission())
	}
	return ""
}

func validateProtoStaffMethod(proc string, ext *commonv1.MethodAuthRule) string {
	if ext.GetScope() != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Sprintf("PLANE_STAFF procedure %s must not set scope (%s)", proc, ext.GetScope())
	}
	if ext.GetAllowMachine() {
		return fmt.Sprintf("PLANE_STAFF procedure %s must not set allow_machine=true", proc)
	}
	perm := ext.GetPermission()
	if perm != "" && (!strings.HasPrefix(perm, authctx.StaffPermissionPrefix) || len(perm) <= len(authctx.StaffPermissionPrefix)) {
		return fmt.Sprintf("PLANE_STAFF procedure %s permission must start with %q, got %q", proc, authctx.StaffPermissionPrefix, perm)
	}
	return ""
}

func validateProtoCustomerMethod(proc string, ext *commonv1.MethodAuthRule) string {
	perm := ext.GetPermission()
	switch ext.GetScope() {
	case commonv1.AuthScope_AUTH_SCOPE_ACCOUNT:
		if !ext.GetAllowMachine() {
			if perm != "" {
				return fmt.Sprintf("AUTH_SCOPE_ACCOUNT procedure %s with allow_machine=false must omit permission, got %q", proc, perm)
			}
			return ""
		}
		return validateProtoCustomerPermission(proc, perm)
	case commonv1.AuthScope_AUTH_SCOPE_TEAM:
		return validateProtoCustomerPermission(proc, perm)
	case commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED:
		return fmt.Sprintf("PLANE_CUSTOMER procedure %s requires AUTH_SCOPE_ACCOUNT or AUTH_SCOPE_TEAM", proc)
	default:
		return fmt.Sprintf("PLANE_CUSTOMER procedure %s has unsupported scope %v", proc, ext.GetScope())
	}
}

func validateProtoCustomerPermission(proc, perm string) string {
	if perm == "" {
		return fmt.Sprintf("PLANE_CUSTOMER procedure %s requires a non-empty permission", proc)
	}
	if perm == string(authctx.Public) || perm == reservedAuthenticatedPerm || strings.HasPrefix(perm, authctx.StaffPermissionPrefix) {
		return fmt.Sprintf("PLANE_CUSTOMER procedure %s must not use reserved or staff permission %q", proc, perm)
	}
	return ""
}

func isValidProtoPlane(plane commonv1.Plane) bool {
	switch plane {
	case commonv1.Plane_PLANE_CUSTOMER,
		commonv1.Plane_PLANE_STAFF,
		commonv1.Plane_PLANE_INTERNAL:
		return true
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return false
	default:
		return false
	}
}

func protoServiceFile(sd protoreflect.ServiceDescriptor) string {
	if fd := sd.ParentFile(); fd != nil && fd.Path() != "" {
		return fd.Path()
	}
	return string(sd.FullName())
}
