package transport

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func mapItems[S, T any](items []S, convert func(S) T) []T {
	result := make([]T, 0, len(items))
	for _, item := range items {
		result = append(result, convert(item))
	}
	return result
}

func timestamp(value *time.Time) *timestamppb.Timestamp {
	if value == nil {
		return nil
	}
	return timestamppb.New(*value)
}

func idString[T interface{ String() string }](id *T) string {
	if id == nil {
		return ""
	}
	return (*id).String()
}

func formatOptionalUUID(id *uuid.UUID, format func(uuid.UUID) string) string {
	if id == nil {
		return ""
	}
	return format(*id)
}

func permissionStrings(perms []authctx.Permission) []string {
	if len(perms) == 0 {
		return nil
	}
	out := make([]string, 0, len(perms))
	for _, perm := range perms {
		if perm != "" {
			out = append(out, string(perm))
		}
	}
	return out
}

func (o Options) avatarURL(objectKey string) string {
	if !o.AvatarsEnabled {
		return ""
	}
	return public.AvatarURL(public.AvatarBaseURL(o.PublicBaseURL, o.AvatarPublicBaseURL), objectKey)
}

func (o Options) toProtoUser(u public.User) *iamv1.User {
	return &iamv1.User{
		Id:          u.ID.String(),
		Email:       u.Email,
		DisplayName: u.DisplayName,
		CreatedAt:   timestamppb.New(u.CreatedAt),
		Locale:      u.Locale,
		Status:      string(u.Status),
		AvatarUrl:   o.avatarURL(u.AvatarObjectKey),
		Handle:      u.Handle,
	}
}

func (o Options) toProtoTenant(t public.Tenant) *iamv1.Tenant {
	return &iamv1.Tenant{
		Id:          t.ID.String(),
		Slug:        t.Slug,
		DisplayName: t.DisplayName,
		CreatedBy:   t.CreatedBy.String(),
		CreatedAt:   timestamppb.New(t.CreatedAt),
		Status:      string(t.Status),
		DeleteAfter: timestamp(t.DeleteAfter),
		Suspended:   t.IsSuspended(),
		SuspendedAt: timestamp(t.SuspendedAt),
		AvatarUrl:   o.avatarURL(t.AvatarObjectKey),
	}
}

func (o Options) toProtoTenantMember(m public.TenantMember) *iamv1.TenantMember {
	return &iamv1.TenantMember{
		TenantId:    m.TenantID.String(),
		UserId:      m.UserID.String(),
		Role:        string(m.Role),
		JoinedAt:    timestamppb.New(m.JoinedAt),
		Email:       m.Email,
		DisplayName: m.DisplayName,
		UserStatus:  string(m.UserStatus),
		AvatarUrl:   o.avatarURL(m.AvatarObjectKey),
		Handle:      m.Handle,
	}
}

func (o Options) toProtoMembership(m public.Membership) *iamv1.TenantMembership {
	return &iamv1.TenantMembership{Tenant: o.toProtoTenant(m.Tenant), Member: o.toProtoTenantMember(m.Member)}
}

func toProtoSession(s public.SessionView) *iamv1.Session {
	return &iamv1.Session{
		Id: public.FormatSessionID(s.ID), UserAgentSummary: s.UserAgentSummary, IpMasked: s.IPMasked,
		CreatedAt: timestamppb.New(s.CreatedAt), LastSeenAt: timestamppb.New(s.LastSeenAt), ExpiresAt: timestamppb.New(s.ExpiresAt), IsCurrent: s.Current,
	}
}

func toProtoInvitation(i public.TenantInvitation) *iamv1.TenantInvitation {
	msg := &iamv1.TenantInvitation{
		Id: i.ID.String(), TenantId: i.TenantID.String(), Email: i.EmailNormalized, Role: string(i.Role), InvitedByUserId: i.InvitedByUserID.String(),
		Status: string(i.Status), ExpiresAt: timestamppb.New(i.ExpiresAt), AcceptedByUserId: idString(i.AcceptedByUserID),
		AcceptedAt: timestamp(i.AcceptedAt), CreatedAt: timestamppb.New(i.CreatedAt),
	}
	if !i.UpdatedAt.IsZero() {
		msg.UpdatedAt = timestamppb.New(i.UpdatedAt)
	}
	return msg
}

func toProtoTenantKey(k public.TenantAPIKey) *iamv1.TenantAPIKey {
	return &iamv1.TenantAPIKey{
		Id: public.FormatTenantAPIKeyID(k.ID), TenantId: k.TenantID.String(), Name: k.Name, KeyPrefix: k.KeyPrefix, Scopes: k.Scopes, Environment: k.Environment,
		CreatedByUserId: k.CreatedByUserID.String(), ExpiresAt: timestamp(k.ExpiresAt), GraceEndsAt: timestamp(k.GraceEndsAt),
		RotatedFromId: formatOptionalUUID(k.RotatedFromID, public.FormatTenantAPIKeyID), LastUsedAt: timestamp(k.LastUsedAt), RevokedAt: timestamp(k.RevokedAt), CreatedAt: timestamppb.New(k.CreatedAt),
	}
}

func toProtoPAT(p public.PersonalAccessToken) *iamv1.PersonalAccessToken {
	return &iamv1.PersonalAccessToken{
		Id: public.FormatPersonalAccessTokenID(p.ID), UserId: p.UserID.String(), Name: p.Name, TokenPrefix: p.TokenPrefix, Scopes: p.Scopes, ScopedTenantId: idString(p.ScopedTenantID),
		Environment: p.Environment, ExpiresAt: timestamppb.New(p.ExpiresAt), GraceEndsAt: timestamp(p.GraceEndsAt), RotatedFromId: formatOptionalUUID(p.RotatedFromID, public.FormatPersonalAccessTokenID),
		LastUsedAt: timestamp(p.LastUsedAt), RevokedAt: timestamp(p.RevokedAt), CreatedAt: timestamppb.New(p.CreatedAt),
	}
}

func toProtoPasskey(key public.Passkey) *iamv1.Passkey {
	msg := &iamv1.Passkey{
		Id: public.FormatPasskeyID(key.ID), Nickname: key.Nickname, CreatedAt: timestamppb.New(key.CreatedAt),
		BackupEligible: key.BackupEligible, BackupState: key.BackupState,
		CredentialId: key.CredentialID, Aaguid: key.AAGUID,
	}
	if key.LastUsedAt != nil {
		msg.LastUsedAt = timestamppb.New(*key.LastUsedAt)
	}
	return msg
}

func toProtoPendingEmailChange(p public.PendingEmailChange) *iamv1.PendingEmailChange {
	return &iamv1.PendingEmailChange{
		RequestId: public.FormatEmailChangeID(p.RequestID),
		NewEmail:  p.NewEmail,
		ExpiresAt: timestamppb.New(p.ExpiresAt),
		CreatedAt: timestamppb.New(p.CreatedAt),
	}
}

func toProtoLegalDocument(doc public.LegalDocument) *iamv1.LegalDocument {
	return &iamv1.LegalDocument{
		Type:    doc.Type,
		Version: doc.Version,
		Url:     doc.URL,
	}
}

func fromProtoAcceptedLegalDocuments(items []*iamv1.AcceptedLegalDocument) []public.AcceptedLegalDocument {
	if len(items) == 0 {
		return nil
	}
	out := make([]public.AcceptedLegalDocument, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, public.AcceptedLegalDocument{
			Type:    item.GetType(),
			Version: item.GetVersion(),
		})
	}
	return out
}

func toProtoSignupTenantMode(mode public.SignupTenantMode) iamv1.SignupTenantMode {
	switch mode {
	case public.SignupTenantModeCreatePersonal:
		return iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_CREATE_PERSONAL
	case public.SignupTenantModeJoinInvitedTenant:
		return iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_JOIN_INVITED_TENANT
	case public.SignupTenantModeBootstrapInstance:
		return iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_BOOTSTRAP_INSTANCE
	case public.SignupTenantModeJoinDefaultTenant:
		return iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_JOIN_DEFAULT_TENANT
	default:
		return iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_UNSPECIFIED
	}
}

func toProtoPendingSignup(p public.PendingSignup) *iamv1.PendingSignup {
	return &iamv1.PendingSignup{
		Email:                  p.Email,
		AuthMethod:             p.AuthMethod,
		OauthProvider:          p.OAuthProvider,
		SuggestedDisplayName:   p.SuggestedDisplayName,
		SuggestedTenantName:    p.SuggestedTenantName,
		TenantMode:             toProtoSignupTenantMode(p.TenantMode),
		InvitedTenantName:      p.InvitedTenantName,
		InvitedRole:            string(p.InvitedRole),
		Locale:                 p.Locale,
		ReturnTo:               p.ReturnTo,
		RequiredLegalDocuments: mapItems(p.RequiredLegalDocuments, toProtoLegalDocument),
		ExpiresAt:              timestamppb.New(p.ExpiresAt),
	}
}

func setNoStoreHeader(ctx context.Context) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	}
}

func noStore[T any](ctx context.Context, msg *T) *T {
	setNoStoreHeader(ctx)
	return msg
}

func sensitiveResponse[T any](ctx context.Context, msg *T) *T {
	return noStore(ctx, msg)
}

func backfillWideEventAuth(ctx context.Context, plane authctx.Plane, actorID, tenantID uuid.UUID) {
	we := telemetry.WideEventFromContext(ctx)
	if we == nil {
		return
	}
	var actorStr, tenantStr string
	if actorID != uuid.Nil() {
		actorStr = actorID.String()
	}
	if tenantID != uuid.Nil() {
		tenantStr = tenantID.String()
	}
	we.SetAuth(string(plane), actorStr, tenantStr)
}

func setCustomerSessionCookie(ctx context.Context, opts Options, token string, expires time.Time) {
	writeSessionCookies(ctx, public.SessionCookieName(opts.SessionCookieName, false), public.SessionCookieName(opts.SessionCookieName, true), token, expires)
}

func customerSessionCookies(ctx context.Context, opts Options, token string, expires time.Time) []*http.Cookie {
	return sessionCookies(ctx, public.SessionCookieName(opts.SessionCookieName, false), public.SessionCookieName(opts.SessionCookieName, true), token, expires)
}

func writeSessionCookies(ctx context.Context, secureName, localName, token string, expires time.Time) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range sessionCookies(ctx, secureName, localName, token, expires) {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func sessionCookies(ctx context.Context, secureName, localName, token string, expires time.Time) []*http.Cookie {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	activeName := secureName
	if local && localName != "" {
		activeName = localName
	}
	cookie := newSessionCookie(activeName, local, token, expires)
	cookies := []*http.Cookie{cookie}
	if local && secureName != cookie.Name {
		// The edge prefers an existing secure cookie even locally. Clear it on local
		// login and logout so it cannot shadow or resurrect a browser session.
		cookies = append(cookies, newSessionCookie(secureName, false, "", time.Time{}))
	}
	return cookies
}

func newSessionCookie(name string, local bool, token string, expires time.Time) *http.Cookie {
	cookie := &http.Cookie{ // #nosec G124 -- Secure is disabled only on the separately named loopback HTTP cookie; TLS and Logout flags are tested.
		Name: name, Value: token,
		Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: !local, Expires: expires,
	}
	if token == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}
	return cookie
}

func mfaTicketCookies(ctx context.Context, opts Options, ticket string) []*http.Cookie {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	ttl := opts.mfaTicketTTL()
	activeName := public.MFATicketCookieName(local)
	cookies := []*http.Cookie{newMFATicketCookie(activeName, local, ticket, ttl)}
	if local && activeName != public.HostMFATicketCookieName {
		cookies = append(cookies, newMFATicketCookie(public.HostMFATicketCookieName, false, "", ttl))
	}
	return cookies
}

func setMFATicketCookie(ctx context.Context, opts Options, ticket string) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range mfaTicketCookies(ctx, opts, ticket) {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func clearMFATicketCookie(ctx context.Context, opts Options) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range mfaTicketCookies(ctx, opts, "") {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func signupTicketCookies(ctx context.Context, opts Options, ticket string) []*http.Cookie {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	ttl := opts.signupTicketTTL()
	activeName := public.SignupTicketCookieName(local)
	cookies := []*http.Cookie{newMFATicketCookie(activeName, local, ticket, ttl)}
	if local && activeName != public.HostSignupTicketCookieName {
		cookies = append(cookies, newMFATicketCookie(public.HostSignupTicketCookieName, false, "", ttl))
	}
	return cookies
}

func setSignupTicketCookie(ctx context.Context, opts Options, ticket string) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range signupTicketCookies(ctx, opts, ticket) {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func clearSignupTicketCookie(ctx context.Context, opts Options) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range signupTicketCookies(ctx, opts, "") {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func oneTapNonceCookies(ctx context.Context, opts Options, secret string) []*http.Cookie {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	ttl := opts.oneTapNonceTTL()
	activeName := public.OneTapNonceCookieName(local)
	cookies := []*http.Cookie{newMFATicketCookie(activeName, local, secret, ttl)}
	if local && activeName != public.HostOneTapNonceCookieName {
		cookies = append(cookies, newMFATicketCookie(public.HostOneTapNonceCookieName, false, "", ttl))
	}
	return cookies
}

func setOneTapNonceCookie(ctx context.Context, opts Options, secret string) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range oneTapNonceCookies(ctx, opts, secret) {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func clearOneTapNonceCookie(ctx context.Context, opts Options) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range oneTapNonceCookies(ctx, opts, "") {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func admissionTicketCookies(ctx context.Context, opts Options, ticket string, ttl time.Duration) []*http.Cookie {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	if ttl <= 0 {
		ttl = opts.admissionTicketTTL()
	}
	activeName := public.AdmissionTicketCookieName(local)
	cookies := []*http.Cookie{newMFATicketCookie(activeName, local, ticket, ttl)}
	if local && activeName != public.HostAdmissionTicketCookieName {
		cookies = append(cookies, newMFATicketCookie(public.HostAdmissionTicketCookieName, false, "", ttl))
	}
	return cookies
}

func setAdmissionTicketCookie(ctx context.Context, opts Options, ticket string, ttl time.Duration) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	for _, cookie := range admissionTicketCookies(ctx, opts, ticket, ttl) {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, cookie.String())
	}
}

func hasAppErrCode(err error, codes ...string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && slices.Contains(codes, ae.Code)
}

func newMFATicketCookie(name string, local bool, ticket string, ttl time.Duration) *http.Cookie {
	maxAge := max(1, int(ttl/time.Second))
	cookie := &http.Cookie{ // #nosec G124 -- Secure is disabled only on the separately named loopback HTTP cookie.
		Name:     name,
		Value:    ticket,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !local,
		SameSite: http.SameSiteLaxMode,
	}
	if ticket == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}
	return cookie
}

func sessionActor(ctx context.Context) (public.UserID, uuid.UUID, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession {
		return public.UserID{}, uuid.Nil(), apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "browser session required")
	}
	id, err := public.ParseSessionUUID(ac.SessionID)
	if err != nil || ac.ActorID == uuid.Nil() {
		return public.UserID{}, uuid.Nil(), apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
	}
	return public.UserIDFromUUID(ac.ActorID), id, nil
}

func factorActor(ctx context.Context) (public.SessionActor, error) {
	user, id, err := sessionActor(ctx)
	return public.SessionActor{UserID: user, SessionID: id}, err
}

func loginClient(ctx context.Context) public.LoginClient {
	meta := httpkit.RequestMetaFromContext(ctx)
	return public.LoginClient{ClientIP: meta.ClientIP, UserAgent: meta.UserAgent}
}

func userActor(ctx context.Context) public.UserID {
	ac, _ := authctx.FromContext(ctx)
	return public.UserIDFromUUID(ac.ActorID)
}

func customerUserPrincipal(ctx context.Context) (public.UserID, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.Plane != authctx.PlaneCustomer || ac.ActorID == uuid.Nil() || ac.CredentialKind == authctx.CredentialTenantAPIKey {
		return public.UserID{}, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "a user principal is required")
	}
	return public.UserIDFromUUID(ac.ActorID), nil
}

func tenantActor(ctx context.Context) (public.TenantActor, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return public.TenantActor{}, err
	}
	return public.TenantActor{TenantID: public.TenantIDFromUUID(ac.TenantID), ActorID: public.UserIDFromUUID(ac.ActorID)}, nil
}

func userTenantActor(ctx context.Context) (public.TenantActor, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.CredentialKind == authctx.CredentialTenantAPIKey {
		return public.TenantActor{}, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "a user principal is required")
	}
	return tenantActor(ctx)
}

func browserTenantActor(ctx context.Context) (public.TenantActor, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession {
		return public.TenantActor{}, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "browser session is required")
	}
	return tenantActor(ctx)
}

func patMutationActor(ctx context.Context) (public.UserID, uuid.UUID, error) {
	ac, err := authctx.RequireCustomerActor(ctx)
	if err != nil {
		return public.UserID{}, uuid.Nil(), err
	}
	if ac.CredentialKind == authctx.CredentialPAT {
		return public.UserIDFromUUID(ac.ActorID), uuid.Nil(), nil
	}
	id, err := public.ParseSessionUUID(ac.SessionID)
	if err != nil {
		return public.UserID{}, uuid.Nil(), apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
	}
	return public.UserIDFromUUID(ac.ActorID), id, nil
}

func keyMutationActor(ctx context.Context) (public.TenantActor, uuid.UUID, error) {
	ac, err := authctx.RequireCustomerActor(ctx)
	if err != nil {
		return public.TenantActor{}, uuid.Nil(), err
	}
	var sessionID uuid.UUID
	if ac.CredentialKind != authctx.CredentialPAT {
		id, parseErr := public.ParseSessionUUID(ac.SessionID)
		if parseErr != nil {
			return public.TenantActor{}, uuid.Nil(), apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
		}
		sessionID = id
	}
	actor, err := tenantActor(ctx)
	if err != nil {
		return public.TenantActor{}, uuid.Nil(), err
	}
	return actor, sessionID, nil
}

func parseRole(raw string) public.Role {
	return public.Role(strings.ToUpper(strings.TrimSpace(raw)))
}

func wrapFieldErrorFrom(err error, field, safeMessage string) error {
	vcode := apperr.ViolationInvalidFormat
	if ae, ok := errors.AsType[*apperr.Error](err); ok && len(ae.Violations) > 0 && ae.Violations[0].Code != "" {
		vcode = ae.Violations[0].Code
	}
	return apperr.WrapFieldError(err, public.CodeInvalidInput, safeMessage, field, vcode, safeMessage)
}

func parseMemberUserID(rawUser string) (public.UserID, error) {
	return parseUserIDParam(rawUser)
}

func tenantMemberInput(ctx context.Context, rawUser string) (public.TenantMemberInput, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return public.TenantMemberInput{}, err
	}
	uid, err := parseMemberUserID(rawUser)
	return public.TenantMemberInput{TenantActor: actor, UserID: uid}, err
}

func browserTenantMemberInput(ctx context.Context, rawUser string) (public.TenantMemberInput, error) {
	actor, err := browserTenantActor(ctx)
	if err != nil {
		return public.TenantMemberInput{}, err
	}
	uid, err := parseMemberUserID(rawUser)
	return public.TenantMemberInput{TenantActor: actor, UserID: uid}, err
}

func parseTenantIDParam(raw string) (public.TenantID, error) {
	id, err := public.ParseTenantUUID(raw)
	if err != nil {
		return public.TenantID{}, err
	}
	return public.TenantIDFromUUID(id), nil
}

func parseUserIDParam(raw string) (public.UserID, error) {
	id, err := public.ParseUserUUID(raw)
	if err != nil {
		return public.UserID{}, err
	}
	return public.UserIDFromUUID(id), nil
}

func optionalScopedTenant(raw string) (public.TenantID, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return public.TenantID{}, false, nil
	}
	id, err := public.ParseTenantUUID(trimmed)
	if err != nil {
		return public.TenantID{}, false, wrapFieldErrorFrom(err, "scoped_tenant_id", "valid scoped_tenant_id is required")
	}
	return public.TenantIDFromUUID(id), true, nil
}

func optionalTenantPtr(raw string) (*public.TenantID, error) {
	id, ok, err := optionalScopedTenant(raw)
	if err != nil || !ok {
		return nil, err
	}
	return &id, nil
}

func optionalExpiry(ts *timestamppb.Timestamp) (time.Time, bool, error) {
	if ts == nil {
		return time.Time{}, false, nil
	}
	if err := ts.CheckValid(); err != nil {
		return time.Time{}, false, apperr.FieldError(public.CodeInvalidInput, "valid expires_at is required", "expires_at", apperr.ViolationInvalidFormat, "must be a valid timestamp")
	}
	return ts.AsTime(), true, nil
}

func rotationInput(rawID string, parse func(string) (uuid.UUID, error), hasGrace bool, seconds int32) (public.RotateCredentialInput, error) {
	id, err := parse(rawID)
	out := public.RotateCredentialInput{ID: id}
	if hasGrace {
		out.Grace = new(time.Duration(seconds) * time.Second)
	}
	return out, err
}
