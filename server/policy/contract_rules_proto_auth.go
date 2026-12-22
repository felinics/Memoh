package policy

import (
	"fmt"
	"regexp"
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

var captchaActionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

// CheckProtoAuthDescriptors validates package naming, memoh.common.v1.service_auth,
// 4-axis memoh.common.v1.method_auth, and optional memoh.common.v1.captcha annotations
// across every service and RPC method declared in files.
func CheckProtoAuthDescriptors(files ...protoreflect.FileDescriptor) []Violation {
	var violations []Violation
	seenCaptchaActions := make(map[string]string)
	for _, fd := range files {
		if fd == nil {
			continue
		}
		violations = append(violations, CheckProtoPackageNaming(fd)...)
		services := fd.Services()
		for i := range services.Len() {
			violations = append(violations, checkServiceDescriptorAuth(services.Get(i), seenCaptchaActions)...)
		}
	}
	return violations
}

// CheckServiceDescriptorAuth validates memoh.common.v1.service_auth, every method's 4-axis
// memoh.common.v1.method_auth rule, and any optional memoh.common.v1.captcha rule on sd.
func CheckServiceDescriptorAuth(sd protoreflect.ServiceDescriptor) []Violation {
	return checkServiceDescriptorAuth(sd, make(map[string]string))
}

func checkServiceDescriptorAuth(sd protoreflect.ServiceDescriptor, seenCaptchaActions map[string]string) []Violation {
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
	return validateServiceMethodsAuth(sd, plane, seenCaptchaActions)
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

func validateServiceMethodsAuth(
	sd protoreflect.ServiceDescriptor,
	plane commonv1.Plane,
	seenCaptchaActions map[string]string,
) []Violation {
	file := protoServiceFile(sd)
	methods := sd.Methods()
	var out []Violation
	for i := range methods.Len() {
		md := methods.Get(i)
		proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
		authExt, msg := validateProtoMethodRule(plane, proc, md)
		if msg != "" {
			out = append(out, Violation{
				Rule:    ruleProtoAuthContract,
				File:    file,
				Message: msg,
			})
		}
		action, captchaMsg := validateProtoCaptchaRule(plane, authExt, proc, md)
		if captchaMsg != "" {
			out = append(out, Violation{
				Rule:    ruleProtoAuthContract,
				File:    file,
				Message: captchaMsg,
			})
			continue
		}
		if action != "" {
			if prevProc, dup := seenCaptchaActions[action]; dup && prevProc != proc {
				out = append(out, Violation{
					Rule:    ruleProtoAuthContract,
					File:    file,
					Message: fmt.Sprintf("procedure %s reuses (memoh.common.v1.captcha) action %q already declared on %s", proc, action, prevProc),
				})
				continue
			}
			seenCaptchaActions[action] = proc
		}
	}
	return out
}

func validateProtoMethodRule(plane commonv1.Plane, proc string, md protoreflect.MethodDescriptor) (*commonv1.MethodAuthRule, string) {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_MethodAuth) {
		return nil, fmt.Sprintf("procedure %s is missing mandatory (memoh.common.v1.method_auth) option", proc)
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_MethodAuth).(*commonv1.MethodAuthRule)
	if !ok || ext == nil {
		return nil, fmt.Sprintf("procedure %s has invalid (memoh.common.v1.method_auth) extension", proc)
	}
	authReq := ext.GetAuth()
	rawPerm := ext.GetPermission()
	if rawPerm != strings.TrimSpace(rawPerm) {
		return ext, fmt.Sprintf("procedure %s permission %q must not have leading or trailing whitespace", proc, rawPerm)
	}
	switch authReq {
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC:
		return ext, validateProtoPublicMethod(plane, proc, ext)
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED:
		return ext, validateProtoRequiredMethod(plane, proc, ext)
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_UNSPECIFIED:
		return ext, fmt.Sprintf("procedure %s has AUTH_REQUIREMENT_UNSPECIFIED in (memoh.common.v1.method_auth)", proc)
	default:
		return ext, fmt.Sprintf("procedure %s has unknown auth requirement %v in (memoh.common.v1.method_auth)", proc, authReq)
	}
}

func validateProtoCaptchaRule(
	plane commonv1.Plane,
	authExt *commonv1.MethodAuthRule,
	proc string,
	md protoreflect.MethodDescriptor,
) (string, string) {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_Captcha) {
		return "", ""
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_Captcha).(*commonv1.CaptchaRule)
	if !ok || ext == nil {
		return "", fmt.Sprintf("procedure %s has invalid (memoh.common.v1.captcha) extension", proc)
	}
	if plane != commonv1.Plane_PLANE_CUSTOMER {
		return "", fmt.Sprintf("procedure %s declares (memoh.common.v1.captcha), which is only allowed on PLANE_CUSTOMER procedures", proc)
	}
	if md.IsStreamingClient() || md.IsStreamingServer() {
		return "", fmt.Sprintf("procedure %s declares (memoh.common.v1.captcha), which is not allowed on streaming RPCs", proc)
	}
	if authExt != nil {
		if authExt.GetAllowMachine() {
			return "", fmt.Sprintf("procedure %s declares (memoh.common.v1.captcha), which is not allowed when allow_machine=true", proc)
		}
		if authExt.GetAuth() != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC &&
			authExt.GetAuth() != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
			return "", fmt.Sprintf("procedure %s declares (memoh.common.v1.captcha) with unsupported auth requirement %v", proc, authExt.GetAuth())
		}
	}
	rawAction := ext.GetAction()
	if rawAction != strings.TrimSpace(rawAction) {
		return "", fmt.Sprintf("procedure %s captcha action %q must not have leading or trailing whitespace", proc, rawAction)
	}
	if !captchaActionPattern.MatchString(rawAction) {
		return "", fmt.Sprintf("procedure %s captcha action %q must match ^[a-z][a-z0-9_]{1,63}$", proc, rawAction)
	}
	return rawAction, ""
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
	if ext.GetSkipSessionRenewal() {
		return fmt.Sprintf("AUTH_REQUIREMENT_PUBLIC procedure %s must not set skip_session_renewal=true", proc)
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
	if ext.GetSkipSessionRenewal() {
		return fmt.Sprintf("PLANE_INTERNAL procedure %s must not set skip_session_renewal=true", proc)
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
	case commonv1.AuthScope_AUTH_SCOPE_TENANT:
		return validateProtoCustomerPermission(proc, perm)
	case commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED:
		return fmt.Sprintf("PLANE_CUSTOMER procedure %s requires AUTH_SCOPE_ACCOUNT or AUTH_SCOPE_TENANT", proc)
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
