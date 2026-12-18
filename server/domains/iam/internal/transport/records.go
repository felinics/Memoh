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

func toProtoUser(u public.User) *iamv1.User {
	return &iamv1.User{
		Id:          u.ID.String(),
		Email:       u.Email,
		DisplayName: u.DisplayName,
		CreatedAt:   timestamppb.New(u.CreatedAt),
		Locale:      u.Locale,
		Status:      string(u.Status),
	}
}

func toProtoTeam(t public.Team) *iamv1.Team {
	return &iamv1.Team{
		Id:          t.ID.String(),
		Slug:        t.Slug,
		DisplayName: t.DisplayName,
		CreatedBy:   t.CreatedBy.String(),
		CreatedAt:   timestamppb.New(t.CreatedAt),
		Status:      string(t.Status),
		DeleteAfter: timestamp(t.DeleteAfter),
		Suspended:   t.IsSuspended(),
		SuspendedAt: timestamp(t.SuspendedAt),
	}
}

func toProtoTeamMember(m public.TeamMember) *iamv1.TeamMember {
	return &iamv1.TeamMember{
		TeamId:      m.TeamID.String(),
		UserId:      m.UserID.String(),
		Role:        string(m.Role),
		JoinedAt:    timestamppb.New(m.JoinedAt),
		Email:       m.Email,
		DisplayName: m.DisplayName,
		UserStatus:  string(m.UserStatus),
	}
}

func toProtoMembership(m public.Membership) *iamv1.TeamMembership {
	return &iamv1.TeamMembership{Team: toProtoTeam(m.Team), Member: toProtoTeamMember(m.Member)}
}

func toProtoSession(s public.SessionView) *iamv1.Session {
	return &iamv1.Session{
		Id: s.ID.String(), UserAgentSummary: s.UserAgentSummary, IpMasked: s.IPMasked,
		CreatedAt: timestamppb.New(s.CreatedAt), LastSeenAt: timestamppb.New(s.LastSeenAt), ExpiresAt: timestamppb.New(s.ExpiresAt), IsCurrent: s.Current,
	}
}

func toProtoInvitation(i public.TeamInvitation) *iamv1.TeamInvitation {
	msg := &iamv1.TeamInvitation{
		Id: i.ID.String(), TeamId: i.TeamID.String(), Email: i.EmailNormalized, Role: string(i.Role), InvitedByUserId: i.InvitedByUserID.String(),
		Status: string(i.Status), ExpiresAt: timestamppb.New(i.ExpiresAt), AcceptedByUserId: idString(i.AcceptedByUserID),
		AcceptedAt: timestamp(i.AcceptedAt), CreatedAt: timestamppb.New(i.CreatedAt),
	}
	if !i.UpdatedAt.IsZero() {
		msg.UpdatedAt = timestamppb.New(i.UpdatedAt)
	}
	return msg
}

func toProtoTeamKey(k public.TeamAPIKey) *iamv1.TeamAPIKey {
	return &iamv1.TeamAPIKey{
		Id: k.ID.String(), TeamId: k.TeamID.String(), Name: k.Name, KeyPrefix: k.KeyPrefix, Scopes: k.Scopes, Environment: k.Environment,
		CreatedByUserId: k.CreatedByUserID.String(), ExpiresAt: timestamp(k.ExpiresAt), GraceEndsAt: timestamp(k.GraceEndsAt),
		RotatedFromId: idString(k.RotatedFromID), LastUsedAt: timestamp(k.LastUsedAt), RevokedAt: timestamp(k.RevokedAt), CreatedAt: timestamppb.New(k.CreatedAt),
	}
}

func toProtoPAT(p public.PersonalAccessToken) *iamv1.PersonalAccessToken {
	return &iamv1.PersonalAccessToken{
		Id: p.ID.String(), UserId: p.UserID.String(), Name: p.Name, TokenPrefix: p.TokenPrefix, Scopes: p.Scopes, ScopedTeamId: idString(p.ScopedTeamID),
		Environment: p.Environment, ExpiresAt: timestamppb.New(p.ExpiresAt), GraceEndsAt: timestamp(p.GraceEndsAt), RotatedFromId: idString(p.RotatedFromID),
		LastUsedAt: timestamp(p.LastUsedAt), RevokedAt: timestamp(p.RevokedAt), CreatedAt: timestamppb.New(p.CreatedAt),
	}
}

func toProtoPasskey(key public.Passkey) *iamv1.Passkey {
	msg := &iamv1.Passkey{
		Id: key.ID.String(), Nickname: key.Nickname, CreatedAt: timestamppb.New(key.CreatedAt),
		BackupEligible: key.BackupEligible, BackupState: key.BackupState,
	}
	if key.LastUsedAt != nil {
		msg.LastUsedAt = timestamppb.New(*key.LastUsedAt)
	}
	return msg
}

func toProtoPendingEmailChange(p public.PendingEmailChange) *iamv1.PendingEmailChange {
	return &iamv1.PendingEmailChange{
		RequestId:               p.RequestID.String(),
		NewEmail:                p.NewEmail,
		RequiresOldEmailConfirm: p.RequiresOldEmailConfirm,
		OldEmailConfirmedAt:     timestamp(p.OldEmailConfirmedAt),
		NewEmailConfirmedAt:     timestamp(p.NewEmailConfirmedAt),
		ExpiresAt:               timestamppb.New(p.ExpiresAt),
		CreatedAt:               timestamppb.New(p.CreatedAt),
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

func toProtoSignupWorkspaceMode(mode public.SignupWorkspaceMode) iamv1.SignupWorkspaceMode {
	switch mode {
	case public.SignupWorkspaceModeCreatePersonal:
		return iamv1.SignupWorkspaceMode_SIGNUP_WORKSPACE_MODE_CREATE_PERSONAL
	case public.SignupWorkspaceModeJoinInvitedTeam:
		return iamv1.SignupWorkspaceMode_SIGNUP_WORKSPACE_MODE_JOIN_INVITED_TEAM
	case public.SignupWorkspaceModeBootstrapInstance:
		return iamv1.SignupWorkspaceMode_SIGNUP_WORKSPACE_MODE_BOOTSTRAP_INSTANCE
	case public.SignupWorkspaceModeJoinDefaultTeam:
		return iamv1.SignupWorkspaceMode_SIGNUP_WORKSPACE_MODE_JOIN_DEFAULT_TEAM
	default:
		return iamv1.SignupWorkspaceMode_SIGNUP_WORKSPACE_MODE_UNSPECIFIED
	}
}

func toProtoPendingSignup(p public.PendingSignup) *iamv1.PendingSignup {
	return &iamv1.PendingSignup{
		Email:                  p.Email,
		AuthMethod:             p.AuthMethod,
		OauthProvider:          p.OAuthProvider,
		SuggestedDisplayName:   p.SuggestedDisplayName,
		SuggestedTeamName:      p.SuggestedTeamName,
		WorkspaceMode:          toProtoSignupWorkspaceMode(p.WorkspaceMode),
		InvitedTeamName:        p.InvitedTeamName,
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

func backfillWideEventAuth(ctx context.Context, plane authctx.Plane, actorID, teamID uuid.UUID) {
	we := telemetry.WideEventFromContext(ctx)
	if we == nil {
		return
	}
	var actorStr, teamStr string
	if actorID != uuid.Nil() {
		actorStr = actorID.String()
	}
	if teamID != uuid.Nil() {
		teamStr = teamID.String()
	}
	we.SetAuth(string(plane), actorStr, teamStr)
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
	id, err := uuid.Parse(ac.SessionID)
	if err != nil || id == uuid.Nil() || ac.ActorID == uuid.Nil() {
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
	if !ok || ac.Plane != authctx.PlaneCustomer || ac.ActorID == uuid.Nil() || ac.CredentialKind == authctx.CredentialTeamAPIKey {
		return public.UserID{}, apperr.New(apperr.KindPermissionDenied, public.CodeTeamForbidden, "a user principal is required")
	}
	return public.UserIDFromUUID(ac.ActorID), nil
}

func teamActor(ctx context.Context) (public.TeamActor, error) {
	ac, err := authctx.RequireTeam(ctx)
	if err != nil {
		return public.TeamActor{}, err
	}
	return public.TeamActor{TeamID: public.TeamIDFromUUID(ac.TeamID), ActorID: public.UserIDFromUUID(ac.ActorID)}, nil
}

func userTeamActor(ctx context.Context) (public.TeamActor, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.CredentialKind == authctx.CredentialTeamAPIKey {
		return public.TeamActor{}, apperr.New(apperr.KindPermissionDenied, public.CodeTeamForbidden, "a user principal is required")
	}
	return teamActor(ctx)
}

func browserTeamActor(ctx context.Context) (public.TeamActor, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession {
		return public.TeamActor{}, apperr.New(apperr.KindPermissionDenied, public.CodeTeamForbidden, "browser session is required")
	}
	return teamActor(ctx)
}

func keyMutationSessionActor(ctx context.Context) (public.TeamActor, uuid.UUID, error) {
	ac, _ := authctx.FromContext(ctx)
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession {
		return public.TeamActor{}, uuid.Nil(), apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "browser session required to manage team keys")
	}
	id, err := uuid.Parse(ac.SessionID)
	if err != nil || id == uuid.Nil() || ac.ActorID == uuid.Nil() {
		return public.TeamActor{}, uuid.Nil(), apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
	}
	actor, err := teamActor(ctx)
	if err != nil {
		return public.TeamActor{}, uuid.Nil(), err
	}
	return actor, id, nil
}

func parseID(raw, field string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuid.Nil(), apperr.FieldError(public.CodeInvalidInput, "valid "+field+" is required", field, apperr.ViolationRequired, field+" is required")
	}
	id, err := uuid.Parse(trimmed)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), apperr.FieldError(public.CodeInvalidInput, "valid "+field+" is required", field, apperr.ViolationInvalidFormat, "must be a valid UUID")
	}
	return id, nil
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

func teamMemberInput(ctx context.Context, rawUser string) (public.TeamMemberInput, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return public.TeamMemberInput{}, err
	}
	uid, err := parseMemberUserID(rawUser)
	return public.TeamMemberInput{TeamActor: actor, UserID: uid}, err
}

func browserTeamMemberInput(ctx context.Context, rawUser string) (public.TeamMemberInput, error) {
	actor, err := browserTeamActor(ctx)
	if err != nil {
		return public.TeamMemberInput{}, err
	}
	uid, err := parseMemberUserID(rawUser)
	return public.TeamMemberInput{TeamActor: actor, UserID: uid}, err
}

func parseTeamIDParam(raw string) (public.TeamID, error) {
	id, err := public.ParseTeamUUID(raw)
	if err != nil {
		return public.TeamID{}, err
	}
	return public.TeamIDFromUUID(id), nil
}

func parseUserIDParam(raw string) (public.UserID, error) {
	id, err := public.ParseUserUUID(raw)
	if err != nil {
		return public.UserID{}, err
	}
	return public.UserIDFromUUID(id), nil
}

func optionalScopedTeam(raw string) (public.TeamID, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return public.TeamID{}, false, nil
	}
	id, err := public.ParseTeamUUID(trimmed)
	if err != nil {
		return public.TeamID{}, false, wrapFieldErrorFrom(err, "scoped_team_id", "valid scoped_team_id is required")
	}
	return public.TeamIDFromUUID(id), true, nil
}

func optionalTeamPtr(raw string) (*public.TeamID, error) {
	id, ok, err := optionalScopedTeam(raw)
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

func rotationInput(rawID, field string, hasGrace bool, seconds int32) (public.RotateCredentialInput, error) {
	id, err := parseID(rawID, field)
	out := public.RotateCredentialInput{ID: id}
	if hasGrace {
		out.Grace = new(time.Duration(seconds) * time.Second)
	}
	return out, err
}
