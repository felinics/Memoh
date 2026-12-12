package memohcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

const (
	defaultClientName  = "memoh-cli"
	defaultPollSec     = 5
	slowDownBump       = 5 * time.Second
	maxStdinTokenBytes = 4096
)

func (rt *Runtime) authCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "auth",
		Short: "Authenticate and manage stored credentials",
	}
	cmd.Add(
		rt.authLoginCommand(),
		rt.authSetTokenCommand(),
		rt.authWhoamiCommand(),
		rt.authStatusCommand(),
		rt.authLogoutCommand(),
	)
	return cmd
}

func (rt *Runtime) authLoginCommand() *clikit.Command {
	var (
		noBrowser   bool
		promptLogin bool
		useOTP      bool
		email       string
		clientName  string
		scopesRaw   string
		scopedTeam  string
	)
	return &clikit.Command{
		Name:  "login",
		Short: "Sign in via browser device authorization, interactive prompt, or --token",
		Args:  clikit.NoArgs,
		Flags: func(fs *flag.FlagSet) {
			noBrowser, promptLogin, useOTP = false, false, false
			email, clientName, scopesRaw, scopedTeam = "", defaultClientName, "", ""
			fs.BoolVar(&noBrowser, "no-browser", false, "print the verification URL without opening a browser")
			fs.BoolVar(&promptLogin, "prompt", false, "sign in interactively in the terminal and mint a personal access token")
			fs.BoolVar(&useOTP, "otp", false, "use email one-time code instead of password with --prompt")
			fs.StringVar(&email, "email", "", "account email address for --prompt sign-in")
			fs.StringVar(&clientName, "name", defaultClientName, "display name for the minted personal access token")
			fs.StringVar(&scopesRaw, "scopes", "", "comma-separated scopes to request")
			fs.StringVar(&scopedTeam, "team-id", "", "optional team ID to scope the minted token")
		},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			scopes := splitCSV(scopesRaw)
			if tok := strings.TrimSpace(rt.tokenFlag); tok != "" {
				return rt.bindStaticToken(ctx, inv, tok)
			}
			if promptLogin {
				return rt.loginPrompt(ctx, inv, email, useOTP, clientName, scopes, scopedTeam)
			}
			return rt.loginDevice(ctx, inv, noBrowser, clientName, scopes, scopedTeam)
		},
	}
}

func (rt *Runtime) authSetTokenCommand() *clikit.Command {
	var fromStdin bool
	return &clikit.Command{
		Name:  "set-token",
		Short: "Verify and store an existing personal access token",
		Usage: "[token]",
		Args:  clikit.RangeArgs(0, 1),
		Flags: func(fs *flag.FlagSet) {
			fromStdin = false
			fs.BoolVar(&fromStdin, "stdin", false, "read the token from standard input")
		},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			tok, err := readTokenInput(ctx, inv, fromStdin)
			if err != nil {
				return err
			}
			return rt.bindStaticToken(ctx, inv, tok)
		},
	}
}

func readTokenInput(ctx context.Context, inv *clikit.Invocation, fromStdin bool) (string, error) {
	if fromStdin {
		if len(inv.Args) > 0 {
			return "", clikit.Usagef("cannot combine --stdin with a positional token argument")
		}
		raw, err := io.ReadAll(io.LimitReader(inv.Stdin, maxStdinTokenBytes))
		if err != nil {
			return "", err
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", clikit.Usagef("token read from stdin must not be empty")
		}
		return tok, nil
	}
	if len(inv.Args) == 1 {
		tok := strings.TrimSpace(inv.Args[0])
		if tok == "" {
			return "", clikit.Usagef("token must not be empty")
		}
		return tok, nil
	}
	tok, err := clikit.PromptSecret(ctx, inv.Stdin, inv.Stderr, "Token: ")
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", clikit.Usagef("token must not be empty")
	}
	return tok, nil
}

func (rt *Runtime) bindStaticToken(ctx context.Context, inv *clikit.Invocation, token string) error {
	if token == "" {
		return clikit.Usagef("token must not be empty")
	}
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := rt.ServerURL(inv, cfg)
	rpc, err := rt.newRPCWith(server, token, rt.TeamID(inv, cfg))
	if err != nil {
		return err
	}
	me, err := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{})
	if err != nil {
		return err
	}
	profileName := cfg.ResolveName(rt.ProfileName(inv))
	subject := formatUserSubject(me.GetUser())
	if err := store.Update(func(c *clikit.Config) error {
		c.CurrentProfile = profileName
		p := c.Profile(profileName)
		p.Server = server
		p.Token = token
		p.TokenID = ""
		p.Subject = subject
		p.ExpiresAt = time.Time{}
		return nil
	}); err != nil {
		return err
	}
	return inv.Print(clikit.Fields{
		{Key: fieldProfile, Value: profileName},
		{Key: fieldServer, Value: server},
		{Key: fieldSubject, Value: subject},
		{Key: fieldConfig, Value: store.Path},
	})
}

func (rt *Runtime) loginDevice(ctx context.Context, inv *clikit.Invocation, noBrowser bool, clientName string, scopes []string, scopedTeam string) error {
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := rt.ServerURL(inv, cfg)
	rpc, err := rt.newRPCWith(server, "", rt.TeamID(inv, cfg))
	if err != nil {
		return err
	}
	authClient := iamv1connect.NewAuthServiceClient(rpc.Conn())
	startRes, err := authClient.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName:   clientName,
		Scopes:       scopes,
		ScopedTeamId: scopedTeam,
	})
	if err != nil {
		return err
	}

	targetURL := startRes.GetVerificationUriComplete()
	if targetURL == "" {
		targetURL = startRes.GetVerificationUri()
	}
	inv.Infof("Verification code: %s", startRes.GetUserCode())
	clikit.OpenOrPrint(ctx, inv.Stderr, rt.browserOpen, !noBrowser, targetURL)
	inv.Infof("Waiting for browser approval...")

	pollRes, err := rt.pollDeviceToken(ctx, authClient, startRes)
	if err != nil {
		return err
	}
	return rt.saveMintedToken(ctx, inv, store, cfg, server, pollRes.GetAccessToken(), pollRes.GetPat().GetId(), pollRes.GetExpiresAt().AsTime(), scopedTeam)
}

func (rt *Runtime) pollDeviceToken(
	ctx context.Context,
	authClient iamv1connect.AuthServiceClient,
	startRes *iamv1.StartDeviceAuthorizationResponse,
) (*iamv1.PollDeviceTokenResponse, error) {
	interval := time.Duration(max(int(startRes.GetInterval()), defaultPollSec)) * time.Second
	if rt.pollInterval > 0 {
		interval = rt.pollInterval
	}
	deadline := time.Now().Add(time.Duration(max(int(startRes.GetExpiresIn()), 60)) * time.Second)
	for {
		if time.Now().After(deadline) {
			return nil, clikit.Configf("device authorization timed out")
		}
		if err := sleepContext(ctx, interval); err != nil {
			return nil, err
		}
		res, err := authClient.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{
			DeviceCode: startRes.GetDeviceCode(),
		})
		if err == nil {
			return res, nil
		}
		switch deviceErrorReason(err) {
		case iampub.CodeDeviceAuthorizationPending:
			continue
		case iampub.CodeDeviceSlowDown:
			if rt.pollInterval == 0 {
				interval += slowDownBump
			}
			continue
		default:
			return nil, err
		}
	}
}

func (rt *Runtime) loginPrompt(ctx context.Context, inv *clikit.Invocation, email string, useOTP bool, clientName string, scopes []string, scopedTeam string) error {
	store, err := rt.Store(inv)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	server := rt.ServerURL(inv, cfg)
	if strings.TrimSpace(email) == "" {
		if email, err = clikit.Prompt(inv.Stdin, inv.Stderr, "Email: "); err != nil {
			return err
		}
	}

	conn, err := rt.newCookieConnectClient(server)
	if err != nil {
		return err
	}
	activeTeam, err := signInPromptSession(ctx, inv, iamv1connect.NewAuthServiceClient(conn), email, useOTP)
	if err != nil {
		return err
	}

	minted, err := iamv1connect.NewCredentialServiceClient(conn).CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
		Name:         clientName,
		Scopes:       scopes,
		ScopedTeamId: scopedTeam,
	})
	if err != nil {
		return err
	}
	var exp time.Time
	if ts := minted.GetToken().GetExpiresAt(); ts != nil {
		exp = ts.AsTime()
	}
	if scopedTeam != "" {
		activeTeam = scopedTeam
	}
	return rt.saveMintedToken(ctx, inv, store, cfg, server, minted.GetRawToken(), minted.GetToken().GetId(), exp, activeTeam)
}

func signInPromptSession(
	ctx context.Context,
	inv *clikit.Invocation,
	authClient iamv1connect.AuthServiceClient,
	email string,
	useOTP bool,
) (string, error) {
	activeTeam, mfaTicket, err := authenticatePromptSession(ctx, inv, authClient, email, useOTP)
	if err != nil {
		return "", err
	}
	if mfaTicket != "" {
		mfaTeam, mfaErr := completeMFAPrompt(ctx, inv, authClient, mfaTicket)
		if mfaErr != nil {
			return "", mfaErr
		}
		if mfaTeam != "" {
			activeTeam = mfaTeam
		}
	}
	return activeTeam, nil
}

func (rt *Runtime) newCookieConnectClient(server string) (*connect.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := rt.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	hc := &http.Client{Timeout: 60 * time.Second, Jar: jar, Transport: transport}
	return connect.NewClient(connecthttp.NewTransport(hc, strings.TrimRight(server, "/"))), nil
}

func authenticatePromptSession(
	ctx context.Context,
	inv *clikit.Invocation,
	authClient iamv1connect.AuthServiceClient,
	email string,
	useOTP bool,
) (string, string, error) {
	if !useOTP {
		password, err := clikit.PromptSecret(ctx, inv.Stdin, inv.Stderr, "Password: ")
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
		return res.GetActiveTeamId(), res.GetMfaTicket(), nil
	}
	sent, err := authClient.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: email})
	if err != nil {
		return "", "", err
	}
	code, err := clikit.Prompt(inv.Stdin, inv.Stderr, "One-time code: ")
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
	return ver.GetActiveTeamId(), ver.GetMfaTicket(), nil
}

func completeMFAPrompt(ctx context.Context, inv *clikit.Invocation, authClient iamv1connect.AuthServiceClient, mfaTicket string) (string, error) {
	totp, err := clikit.Prompt(inv.Stdin, inv.Stderr, "MFA code (TOTP): ")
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
	return mfaRes.GetActiveTeamId(), nil
}

func (rt *Runtime) saveMintedToken(
	ctx context.Context,
	inv *clikit.Invocation,
	store *clikit.Store,
	cfg *clikit.Config,
	server, rawToken, tokenID string,
	expiresAt time.Time,
	teamID string,
) error {
	subject := ""
	if rpc, err := rt.newRPCWith(server, rawToken, teamID); err == nil {
		if me, meErr := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{}); meErr == nil {
			subject = formatUserSubject(me.GetUser())
		}
	}
	profileName := cfg.ResolveName(rt.ProfileName(inv))
	if err := store.Update(func(c *clikit.Config) error {
		c.CurrentProfile = profileName
		p := c.Profile(profileName)
		p.Server = server
		p.Token = rawToken
		p.TokenID = tokenID
		if teamID != "" {
			p.Team = teamID
		}
		if subject != "" {
			p.Subject = subject
		}
		p.ExpiresAt = expiresAt
		return nil
	}); err != nil {
		return err
	}
	fields := clikit.Fields{
		{Key: fieldProfile, Value: profileName},
		{Key: fieldServer, Value: server},
	}
	if subject != "" {
		fields = append(fields, clikit.Field{Key: fieldSubject, Value: subject})
	}
	if tokenID != "" {
		fields = append(fields, clikit.Field{Key: "token_id", Value: tokenID})
	}
	if !expiresAt.IsZero() {
		fields = append(fields, clikit.Field{Key: "expires_at", Value: expiresAt.UTC().Format(time.RFC3339)})
	}
	fields = append(fields, clikit.Field{Key: fieldConfig, Value: store.Path})
	return inv.Print(fields)
}

func (rt *Runtime) authWhoamiCommand() *clikit.Command {
	return clikit.Unary(
		"whoami",
		"Show the currently authenticated user",
		func(ctx context.Context, inv *clikit.Invocation) (iamv1connect.AccountServiceClient, error) {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return nil, err
			}
			return iamv1connect.NewAccountServiceClient(rpc.Conn()), nil
		},
		iamv1connect.AccountServiceClient.GetMe,
	)
}

func (rt *Runtime) authStatusCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "status",
		Short: "Show active profile and sign-in status",
		Args:  clikit.NoArgs,
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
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
			team := rt.TeamID(inv, cfg)
			p := cfg.Profiles[profileName]
			subject := ""
			expires := ""
			if p != nil {
				subject = p.Subject
				if !p.ExpiresAt.IsZero() {
					expires = p.ExpiresAt.UTC().Format(time.RFC3339)
				}
			}
			authenticated := "false"
			if token != "" {
				rpc, err := rt.newRPCWith(server, token, team)
				if err != nil {
					return err
				}
				me, err := iamv1connect.NewAccountServiceClient(rpc.Conn()).GetMe(ctx, &iamv1.GetMeRequest{})
				if err != nil {
					return err
				}
				authenticated = "true"
				subject = formatUserSubject(me.GetUser())
			}
			return inv.Print(clikit.Fields{
				{Key: fieldProfile, Value: profileName},
				{Key: fieldServer, Value: server},
				{Key: "authenticated", Value: authenticated},
				{Key: fieldSubject, Value: subject},
				{Key: "team", Value: team},
				{Key: "expires_at", Value: expires},
				{Key: fieldConfig, Value: store.Path},
			})
		},
	}
}

func (rt *Runtime) authLogoutCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "logout",
		Short: "Clear stored credentials for the active profile",
		Args:  clikit.NoArgs,
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			store, err := rt.Store(inv)
			if err != nil {
				return err
			}
			cfg, err := store.Load()
			if err != nil {
				return err
			}
			profileName := cfg.ResolveName(rt.ProfileName(inv))
			p := cfg.Profiles[profileName]
			if p != nil && p.Token != "" {
				if rpc, rpcErr := rt.newRPCWith(rt.ServerURL(inv, cfg), p.Token, rt.TeamID(inv, cfg)); rpcErr == nil {
					if p.TokenID != "" {
						_, _ = iamv1connect.NewCredentialServiceClient(rpc.Conn()).RevokePersonalAccessToken(ctx, &iamv1.RevokePersonalAccessTokenRequest{TokenId: p.TokenID})
					} else {
						_, _ = iamv1connect.NewAuthServiceClient(rpc.Conn()).Logout(ctx, &iamv1.LogoutRequest{})
					}
				}
			}
			if err := store.Update(func(c *clikit.Config) error {
				if cur, ok := c.Profiles[profileName]; ok {
					cur.Token = ""
					cur.TokenID = ""
					cur.Subject = ""
					cur.ExpiresAt = time.Time{}
				}
				return nil
			}); err != nil {
				return err
			}
			return inv.Print(clikit.Message(fmt.Sprintf("Signed out profile %q", profileName)))
		},
	}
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

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}
