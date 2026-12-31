package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

const (
	defaultPollSec          = 5
	defaultDeviceExpiresSec = 60
	slowDownBump            = 5 * time.Second
	maxStdinTokenBytes      = 4096
	cookieHTTPTimeout       = 60 * time.Second
	teamLookupPageSize      = int32(100)

	flagNoBrowser      = "no-browser"
	flagPAT            = "pat"
	flagPrompt         = "prompt"
	flagOTP            = "otp"
	flagEmail          = "email"
	flagName           = "name"
	flagScopes         = "scopes"
	flagScopedTenantID = "scoped-tenant-id"
	flagStdin          = "stdin"
	flagBackendURL     = "backend-url"
	flagFile           = "file"
	flagBindWorkspace  = "bind-workspace"

	fieldAuthSource = "auth_source"
	fieldProfile    = "profile"
	fieldServer     = "server"
	fieldSubject    = "subject"
	fieldTeamID     = "team_id"
	fieldSessionID  = "session_id"
	fieldExpiresAt  = "expires_at"
	fieldConfig     = "config"
)

type bindTokenResult struct {
	Profile  string `json:"profile"`
	Server   string `json:"server"`
	Subject  string `json:"subject,omitempty"`
	TenantID string `json:"tenant_id,omitempty"`
	Config   string `json:"config"`
}

type loginResult struct {
	Profile   string    `json:"profile"`
	Server    string    `json:"server"`
	Subject   string    `json:"subject,omitempty"`
	TokenID   string    `json:"token_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Config    string    `json:"config"`
}

type statusResult struct {
	AuthSource    string    `json:"auth_source,omitempty"`
	Profile       string    `json:"profile"`
	Server        string    `json:"server"`
	Authenticated bool      `json:"authenticated"`
	Subject       string    `json:"subject,omitempty"`
	TenantID      string    `json:"tenant_id,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
	Config        string    `json:"config"`
}

type logoutResult struct {
	Profile   string `json:"profile"`
	SignedOut bool   `json:"signed_out"`
}

// NewCommand builds the config command group (aliased as auth).
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:      "config",
		Aliases:   []string{"auth"},
		Short:     "Authenticate and manage stored backend credentials",
		LocalOnly: true,
	}
	cmd.Add(
		loginCommand(rt),
		setTokenCommand(rt),
		whoamiCommand(rt),
		statusCommand(rt),
		logoutCommand(rt),
	)
	return cmd
}

func loginCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "login",
		Short: "Sign in via browser device authorization, interactive prompt, or --token",
		Flags: []clikit.FlagSpec{
			{Name: flagBackendURL, Type: clikit.FlagString, Description: "Backend base URL (alias for --server)"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read bearer access token from a local file"},
			{Name: flagNoBrowser, Type: clikit.FlagBool, Description: "Print the verification URL without opening a browser"},
			{Name: flagPAT, Type: clikit.FlagBool, Description: "Use legacy personal access token device authorization and save to a local profile"},
			{Name: flagPrompt, Type: clikit.FlagBool, Description: "Sign in interactively in the terminal and mint a personal access token"},
			{Name: flagOTP, Type: clikit.FlagBool, Description: "Use email one-time code instead of password with --prompt"},
			{Name: flagEmail, Type: clikit.FlagString, Description: "Account email address for --prompt sign-in"},
			{Name: flagName, Type: clikit.FlagString, Default: runtime.AppName, Description: "Display name for the minted personal access token"},
			{Name: flagScopes, Type: clikit.FlagString, Description: "Comma-separated scopes to request"},
			{Name: flagScopedTenantID, Type: clikit.FlagString, Description: "Optional tenant ID (tnt_...) to scope the minted token"},
			{Name: flagBindWorkspace, Type: clikit.FlagBool, Description: "Bind the locally registered workspace to this native device session after signing in"},
		},
		Annotations: clikit.Annotations{Interactive: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runLogin(ctx, rt, inv)
		},
	}
}

func setTokenCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "set-token",
		Short: "Verify and store an existing personal access token",
		Args: []clikit.ArgSpec{
			{Name: "token", Description: "Personal access token (prefer --stdin or interactive prompt)"},
		},
		Flags: []clikit.FlagSpec{
			{Name: flagStdin, Type: clikit.FlagBool, Description: "Read the token from standard input"},
		},
		Annotations: clikit.Annotations{Idempotent: true, Interactive: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return bindStaticToken(ctx, rt, inv, "", "")
		},
	}
}

func whoamiCommand(rt *runtime.Runtime) *clikit.Command {
	accountClient := func(ctx context.Context, inv *clikit.Invocation) (iamv1connect.AccountServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return iamv1connect.NewAccountServiceClient(rpc.Conn()), nil
	}
	return clikit.Unary(
		"whoami",
		"Show the currently authenticated user",
		accountClient,
		iamv1connect.AccountServiceClient.GetMe,
		clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true}),
	)
}

func statusCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "status",
		Short:       "Show active profile and sign-in status",
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runStatus(ctx, rt, inv)
		},
	}
}

func runStatus(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return err
	}
	if rc.Source == runtime.AuthSourceManaged {
		_, storeErr := rt.Store(inv)
		return storeErr
	}
	if rc.Source == runtime.AuthSourceOwnerDaemon {
		return runNativeStatus(inv, rc)
	}
	return runLegacyStatus(ctx, rt, inv, rc)
}

func runLegacyStatus(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, rc *runtime.ResolvedContext) error {
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	profileName := cfg.ResolveName(rt.ProfileName(inv))
	server := rt.ServerURL(inv, cfg)
	token := rt.Token(inv, cfg)
	tenantID := rt.TenantID(inv, cfg)

	res := statusResult{
		AuthSource: string(rc.Source),
		Profile:    profileName,
		Server:     server,
		TenantID:   tenantID,
		Config:     store.Path,
	}
	if p, ok := cfg.LookupProfile(profileName); ok {
		res.Subject = p.Subject
		res.ExpiresAt = p.ExpiresAt
	}
	if token != "" {
		rpc, rpcErr := rt.NewRPCWith(inv, server, token, tenantID)
		if rpcErr != nil {
			return rpcErr
		}
		me, meErr := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{})
		if meErr != nil {
			return meErr
		}
		res.Authenticated = true
		res.Subject = formatUserSubject(me.GetUser())
	}
	return inv.Print(clikit.Result{Data: res, View: statusFields(res)})
}

func statusFields(res statusResult) clikit.Fields {
	expires := ""
	if !res.ExpiresAt.IsZero() {
		expires = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return clikit.Fields{
		{Key: fieldAuthSource, Value: res.AuthSource},
		{Key: fieldProfile, Value: res.Profile},
		{Key: fieldServer, Value: res.Server},
		{Key: "authenticated", Value: strconv.FormatBool(res.Authenticated)},
		{Key: fieldSubject, Value: res.Subject},
		{Key: fieldTeamID, Value: res.TenantID},
		{Key: fieldExpiresAt, Value: expires},
		{Key: fieldConfig, Value: res.Config},
	}
}

func logoutCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "logout",
		Short:       "Clear stored credentials for the active profile",
		Annotations: clikit.Annotations{Idempotent: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runLogout(ctx, rt, inv)
		},
	}
}

func runLogout(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return err
	}
	if rc.Source == runtime.AuthSourceManaged {
		_, storeErr := rt.Store(inv)
		return storeErr
	}
	if rc.Source == runtime.AuthSourceOwnerDaemon {
		return runNativeLogout(ctx, inv, rc)
	}
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	profileName := cfg.ResolveName(rt.ProfileName(inv))
	if p, ok := cfg.LookupProfile(profileName); ok && p.Token != "" {
		revokeStoredToken(ctx, rt, inv, cfg, p)
	}
	if err := store.Update(func(c *clikit.Config) error {
		if cur, ok := c.LookupProfile(profileName); ok {
			cur.Token = ""
			cur.TokenID = ""
			cur.Subject = ""
			cur.ExpiresAt = time.Time{}
		}
		return nil
	}); err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: logoutResult{Profile: profileName, SignedOut: true},
		View: clikit.Message(fmt.Sprintf("Signed out profile %q", profileName)),
	})
}

func revokeStoredToken(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, cfg *clikit.Config, p *clikit.Profile) {
	rpc, err := rt.NewRPCWith(inv, rt.ServerURL(inv, cfg), p.Token, rt.TenantID(inv, cfg))
	if err != nil {
		return
	}
	if p.TokenID != "" {
		_, _ = iamv1connect.NewCredentialServiceClient(rpc.Conn()).RevokePersonalAccessToken(ctx, &iamv1.RevokePersonalAccessTokenRequest{
			TokenId: p.TokenID,
		})
		return
	}
	_, _ = iamv1connect.NewAuthServiceClient(rpc.Conn()).Logout(ctx, &iamv1.LogoutRequest{})
}

func bindStaticToken(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, token, serverOverride string) error {
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	token, err = resolveStaticTokenInput(ctx, inv, token)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := effectiveServer(rt, inv, cfg, serverOverride)
	subject, resolvedTenantID, err := verifyStaticTokenAndTeam(ctx, rt, inv, cfg, server, token)
	if err != nil {
		return err
	}
	var profileName string
	if err := store.Update(func(c *clikit.Config) error {
		profileName = clikit.ResolveLoginProfileName(c, rt.ProfileName(inv), server)
		c.CurrentProfile = profileName
		p := c.Profile(profileName)
		p.Server = server
		p.Token = token
		p.TokenID = ""
		p.Subject = subject
		if resolvedTenantID != "" {
			p.TenantID = resolvedTenantID
		}
		p.ExpiresAt = time.Time{}
		return nil
	}); err != nil {
		return err
	}
	res := bindTokenResult{
		Profile:  profileName,
		Server:   server,
		Subject:  subject,
		TenantID: resolvedTenantID,
		Config:   store.Path,
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: bindTokenFields(res),
	})
}

func resolveStaticTokenInput(ctx context.Context, inv *clikit.Invocation, token string) (string, error) {
	if token != "" {
		return token, nil
	}
	secret, err := clikit.ReadSecretInput(ctx, inv, inv.Bool(flagStdin), 0, "Token: ", maxStdinTokenBytes)
	if err != nil {
		return "", err
	}
	if secret == "" {
		return "", clikit.Usagef("token must not be empty")
	}
	return secret, nil
}

func verifyStaticTokenAndTeam(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	cfg *clikit.Config,
	server, token string,
) (string, string, error) {
	requestedTeam := explicitTenantID(inv)
	rpcTenant := requestedTeam
	if rpcTenant == "" {
		rpcTenant = rt.TenantID(inv, cfg)
	}
	rpc, err := rt.NewRPCWith(inv, server, token, rpcTenant)
	if err != nil {
		return "", "", err
	}
	me, err := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{})
	if err != nil {
		return "", "", err
	}
	resolvedTenantID := ""
	if requestedTeam != "" {
		resolvedTenantID, err = resolveMemberTenantID(ctx, iamv1connect.NewTenantServiceClient(rpc.Conn()), requestedTeam)
		if err != nil {
			return "", "", err
		}
	}
	return formatUserSubject(me.GetUser()), resolvedTenantID, nil
}

func bindTokenFields(res bindTokenResult) clikit.Fields {
	fields := clikit.Fields{
		{Key: fieldProfile, Value: res.Profile},
		{Key: fieldServer, Value: res.Server},
		{Key: fieldSubject, Value: res.Subject},
	}
	if res.TenantID != "" {
		fields = append(fields, clikit.Field{Key: fieldTeamID, Value: res.TenantID})
	}
	return append(fields, clikit.Field{Key: fieldConfig, Value: res.Config})
}

func explicitTenantID(inv *clikit.Invocation) string {
	if inv == nil {
		return ""
	}
	if inv.FlagSet(runtime.FlagTeam) {
		return strings.TrimSpace(inv.String(runtime.FlagTeam))
	}
	return strings.TrimSpace(inv.Getenv(runtime.EnvTeam))
}

func resolveMemberTenantID(ctx context.Context, tc iamv1connect.TenantServiceClient, target string) (string, error) {
	pageToken := ""
	for {
		res, err := tc.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{
			PageSize:  teamLookupPageSize,
			PageToken: pageToken,
		})
		if err != nil {
			return "", err
		}
		for _, m := range res.GetItems() {
			if t := m.GetTenant(); t != nil && (t.GetId() == target || t.GetSlug() == target) {
				return t.GetId(), nil
			}
		}
		next := res.GetNextPageToken()
		if next == "" || next == pageToken {
			return "", clikit.Usagef("team %q not found in your memberships", target)
		}
		pageToken = next
	}
}

func loginDevice(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	serverOverride string,
	noBrowser bool,
	clientName string,
	scopes []string,
	scopedTenantID string,
) error {
	if noBrowser {
		if chanErr := requireTrustedNoBrowserChannel(inv); chanErr != nil {
			return chanErr
		}
	}
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := effectiveServer(rt, inv, cfg, serverOverride)
	rpc, err := rt.NewRPCWith(inv, server, "", rt.TenantID(inv, cfg))
	if err != nil {
		return err
	}
	authClient := iamv1connect.NewAuthServiceClient(rpc.Conn())
	startRes, err := authClient.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName:     clientName,
		Scopes:         scopes,
		ScopedTenantId: scopedTenantID,
	})
	if err != nil {
		return err
	}

	targetURL := startRes.GetVerificationUriComplete()
	if targetURL == "" {
		targetURL = startRes.GetVerificationUri()
	}
	inv.Infof("Verification code: %s", startRes.GetUserCode())
	clikit.OpenOrPrint(ctx, inv.Stderr, rt.BrowserOpener(), !noBrowser, targetURL)
	inv.Infof("Waiting for browser approval...")

	pollRes, err := pollDeviceToken(ctx, rt, authClient, startRes)
	if err != nil {
		return err
	}
	var exp time.Time
	if ts := pollRes.GetExpiresAt(); ts != nil {
		exp = ts.AsTime()
	}
	return saveMintedToken(ctx, rt, inv, store, server, pollRes.GetAccessToken(), pollRes.GetPat().GetId(), exp, scopedTenantID)
}

func pollDeviceToken(
	ctx context.Context,
	rt *runtime.Runtime,
	authClient iamv1connect.AuthServiceClient,
	startRes *iamv1.StartDeviceAuthorizationResponse,
) (*iamv1.PollDeviceTokenResponse, error) {
	interval := time.Duration(max(int(startRes.GetInterval()), defaultPollSec)) * time.Second
	fixedInterval := false
	if override := rt.PollInterval(); override > 0 {
		interval = override
		fixedInterval = true
	}
	expiresIn := time.Duration(max(int(startRes.GetExpiresIn()), defaultDeviceExpiresSec)) * time.Second
	return clikit.PollDeviceToken(ctx, clikit.DevicePollConfig{
		Interval:          interval,
		SlowDownIncrement: slowDownBump,
		FixedInterval:     fixedInterval,
		ExpiresIn:         expiresIn,
	}, func(pollCtx context.Context) (*iamv1.PollDeviceTokenResponse, string, error) {
		res, err := authClient.PollDeviceToken(pollCtx, &iamv1.PollDeviceTokenRequest{
			DeviceCode: startRes.GetDeviceCode(),
		})
		if err == nil {
			return res, "", nil
		}
		switch deviceErrorReason(err) {
		case iampub.CodeDeviceAuthorizationPending:
			return nil, clikit.DevicePollPending, nil
		case iampub.CodeDeviceSlowDown:
			return nil, clikit.DevicePollSlowDown, nil
		default:
			return nil, "", err
		}
	})
}

func loginPrompt(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	serverOverride string,
	email string,
	useOTP bool,
	clientName string,
	scopes []string,
	scopedTenantID string,
) error {
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := effectiveServer(rt, inv, cfg, serverOverride)
	if strings.TrimSpace(email) == "" {
		if email, err = inv.Prompt("Email: "); err != nil {
			return err
		}
	}

	conn, err := newCookieConnectClient(rt, server)
	if err != nil {
		return err
	}
	activeTenantID, err := signInPromptSession(ctx, inv, iamv1connect.NewAuthServiceClient(conn), email, useOTP)
	if err != nil {
		return err
	}
	minted, err := iamv1connect.NewCredentialServiceClient(conn).CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
		Name:           clientName,
		Scopes:         scopes,
		ScopedTenantId: scopedTenantID,
	})
	if err != nil {
		return err
	}
	var exp time.Time
	if ts := minted.GetToken().GetExpiresAt(); ts != nil {
		exp = ts.AsTime()
	}
	if scopedTenantID != "" {
		activeTenantID = scopedTenantID
	}
	return saveMintedToken(ctx, rt, inv, store, server, minted.GetRawToken(), minted.GetToken().GetId(), exp, activeTenantID)
}

func newCookieConnectClient(rt *runtime.Runtime, server string) (*connect.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := rt.Transport()
	if transport == nil {
		transport = clikit.NewTransport(server)
	}
	hc := &http.Client{Timeout: cookieHTTPTimeout, Jar: jar, Transport: transport}
	return connect.NewClient(connecthttp.NewTransport(hc, strings.TrimRight(server, "/"))), nil
}

func signInPromptSession(
	ctx context.Context,
	inv *clikit.Invocation,
	authClient iamv1connect.AuthServiceClient,
	email string,
	useOTP bool,
) (string, error) {
	activeTenantID, mfaTicket, err := authenticatePromptSession(ctx, inv, authClient, email, useOTP)
	if err != nil {
		return "", err
	}
	if mfaTicket != "" {
		mfaTenantID, mfaErr := completeMFAPrompt(ctx, inv, authClient, mfaTicket)
		if mfaErr != nil {
			return "", mfaErr
		}
		if mfaTenantID != "" {
			activeTenantID = mfaTenantID
		}
	}
	return activeTenantID, nil
}

func authenticatePromptSession(
	ctx context.Context,
	inv *clikit.Invocation,
	authClient iamv1connect.AuthServiceClient,
	email string,
	useOTP bool,
) (string, string, error) {
	if !useOTP {
		password, err := inv.PromptSecret(ctx, "Password: ")
		if err != nil {
			return "", "", err
		}
		res, err := authClient.LoginWithPassword(ctx, &iamv1.LoginWithPasswordRequest{
			Email:    email,
			Password: password,
		})
		if err != nil {
			return "", "", err
		}
		return res.GetActiveTenantId(), res.GetMfaTicket(), nil
	}
	sent, err := authClient.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: email})
	if err != nil {
		return "", "", err
	}
	code, err := inv.Prompt("One-time code: ")
	if err != nil {
		return "", "", err
	}
	ver, err := authClient.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{
		Email:       email,
		ChallengeId: sent.GetChallengeId(),
		Code:        code,
	})
	if err != nil {
		return "", "", err
	}
	return ver.GetActiveTenantId(), ver.GetMfaTicket(), nil
}

func completeMFAPrompt(
	ctx context.Context,
	inv *clikit.Invocation,
	authClient iamv1connect.AuthServiceClient,
	mfaTicket string,
) (string, error) {
	totp, err := inv.Prompt("MFA code (TOTP): ")
	if err != nil {
		return "", err
	}
	mfaRes, err := authClient.VerifyMFAChallenge(ctx, &iamv1.VerifyMFAChallengeRequest{
		MfaTicket: mfaTicket,
		TotpCode:  totp,
	})
	if err != nil {
		return "", err
	}
	return mfaRes.GetActiveTenantId(), nil
}

func saveMintedToken(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	store *clikit.Store,
	server, rawToken, tokenID string,
	expiresAt time.Time,
	tenantID string,
) error {
	subject := lookupSubject(ctx, rt, inv, server, rawToken, tenantID)
	var profileName string
	if err := store.Update(func(c *clikit.Config) error {
		profileName = clikit.ResolveLoginProfileName(c, rt.ProfileName(inv), server)
		c.CurrentProfile = profileName
		p := c.Profile(profileName)
		p.Server = server
		p.Token = rawToken
		p.TokenID = tokenID
		if tenantID != "" {
			p.TenantID = tenantID
		}
		if subject != "" {
			p.Subject = subject
		}
		p.ExpiresAt = expiresAt
		return nil
	}); err != nil {
		return err
	}
	res := loginResult{
		Profile:   profileName,
		Server:    server,
		Subject:   subject,
		TokenID:   tokenID,
		ExpiresAt: expiresAt,
		Config:    store.Path,
	}
	return inv.Print(clikit.Result{Data: res, View: loginFields(res)})
}

func lookupSubject(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, server, rawToken, tenantID string) string {
	rpc, err := rt.NewRPCWith(inv, server, rawToken, tenantID)
	if err != nil {
		return ""
	}
	me, err := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{})
	if err != nil {
		return ""
	}
	return formatUserSubject(me.GetUser())
}

func loginFields(res loginResult) clikit.Fields {
	fields := clikit.Fields{
		{Key: fieldProfile, Value: res.Profile},
		{Key: fieldServer, Value: res.Server},
	}
	if res.Subject != "" {
		fields = append(fields, clikit.Field{Key: fieldSubject, Value: res.Subject})
	}
	if res.TokenID != "" {
		fields = append(fields, clikit.Field{Key: "token_id", Value: res.TokenID})
	}
	if !res.ExpiresAt.IsZero() {
		fields = append(fields, clikit.Field{Key: fieldExpiresAt, Value: res.ExpiresAt.UTC().Format(time.RFC3339)})
	}
	fields = append(fields, clikit.Field{Key: fieldConfig, Value: res.Config})
	return fields
}

func formatUserSubject(u *iamv1.User) string {
	if u == nil {
		return ""
	}
	if u.GetDisplayName() != "" && u.GetEmail() != "" {
		return fmt.Sprintf("%s <%s>", u.GetDisplayName(), u.GetEmail())
	}
	if u.GetEmail() != "" {
		return u.GetEmail()
	}
	return u.GetId()
}

func deviceErrorReason(err error) string {
	rep := clikit.NewErrorReport(err, clikit.ResponseMeta{})
	if rep.Reason != "" {
		return rep.Reason
	}
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		return ce.Message()
	}
	return ""
}
