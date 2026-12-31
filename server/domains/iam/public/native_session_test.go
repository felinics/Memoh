package public_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestNativeTokenPrefixMutualExclusion(t *testing.T) {
	t.Parallel()

	mint := func(prefix string) string {
		t.Helper()
		tok, _, _, err := crypto.GenerateStructuredToken(prefix, 32)
		if err != nil {
			t.Fatalf("GenerateStructuredToken(%q): %v", prefix, err)
		}
		return tok
	}

	rootGrant := mint("mc_ng_live")
	apiTicket := mint("mc_nta_live")
	connTicket := mint("mc_ntc_live")
	linkTicket := mint("mc_ntl_live")
	pat := mint("mc_pat_live")
	tenantKey := mint("mc_tk_live")
	wsCred := mint("mc_wk_live")
	wsEnroll := mint("mc_enr_live")
	devCode := mint("mc_dev")
	nativeDevCode := mint("mc_ndev")
	browserSess := strings.Repeat("A", public.SessionTokenLength)
	toolToken := "wt_abcdefghijklmnopqrstuvwxyz0123456789"

	allTokens := map[string]string{
		"root_grant":       rootGrant,
		"api_ticket":       apiTicket,
		"connector_ticket": connTicket,
		"link_ticket":      linkTicket,
		"pat":              pat,
		"tenant_key":       tenantKey,
		"ws_cred":          wsCred,
		"ws_enroll":        wsEnroll,
		"dev_code":         devCode,
		"native_dev_code":  nativeDevCode,
		"browser_session":  browserSess,
		"tool_token":       toolToken,
	}

	for name, tok := range allTokens {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			isBrowser := public.IsSessionTokenShape(tok)
			machKind := public.MachineCredentialKind(tok)
			isRoot := public.IsNativeRootGrantToken(tok)
			aud, env, isTicket := public.NativeTicketAudienceFromToken(tok)
			isLink := public.IsNativeLinkTicketToken(tok)

			matches := 0
			if isBrowser {
				matches++
			}
			if machKind != "" {
				matches++
			}
			if isRoot {
				matches++
			}
			if isTicket {
				matches++
			}
			if matches > 1 {
				t.Fatalf("token %s matched multiple credential classifiers: browser=%v machine=%q root=%v ticket=%v(%q)",
					name, isBrowser, machKind, isRoot, isTicket, aud)
			}

			switch name {
			case "browser_session":
				if !isBrowser {
					t.Fatal("expected browser_session to match IsSessionTokenShape")
				}
			case "pat":
				if machKind != authctx.CredentialPAT {
					t.Fatalf("pat MachineCredentialKind = %q, want pat", machKind)
				}
			case "tenant_key":
				if machKind != authctx.CredentialTenantAPIKey {
					t.Fatalf("tenant_key MachineCredentialKind = %q, want tenant_api_key", machKind)
				}
			case "root_grant":
				if !isRoot || public.NativeRootGrantEnvironment(tok) != public.EnvLive {
					t.Fatalf("root_grant not recognized as live native root grant")
				}
			case "api_ticket":
				if !isTicket || aud != public.NativeTicketAudienceAPI || env != public.EnvLive || isLink || !aud.IsUserBusinessAudience() {
					t.Fatalf("api_ticket classification = (%q, %q, %v, link=%v)", aud, env, isTicket, isLink)
				}
			case "connector_ticket":
				if !isTicket || aud != public.NativeTicketAudienceConnector || env != public.EnvLive || isLink || !aud.IsUserBusinessAudience() {
					t.Fatalf("connector_ticket classification = (%q, %q, %v, link=%v)", aud, env, isTicket, isLink)
				}
			case "link_ticket":
				if !isTicket || aud != public.NativeTicketAudienceLink || env != public.EnvLive || !isLink || aud.IsUserBusinessAudience() {
					t.Fatalf("link_ticket classification = (%q, %q, %v, link=%v)", aud, env, isTicket, isLink)
				}
			default:
				if matches != 0 {
					t.Fatalf("non-IAM bearer token %s unexpectedly matched IAM classifier", name)
				}
			}
		})
	}

	// Tampered CRC32 must be rejected for all native token families.
	for _, tok := range []string{rootGrant, apiTicket, connTicket, linkTicket} {
		tampered := tok[:len(tok)-1] + "0"
		if tampered == tok {
			tampered = tok[:len(tok)-1] + "1"
		}
		if public.IsNativeRootGrantToken(tampered) {
			t.Fatalf("tampered token %q accepted as root grant", tampered)
		}
		if _, _, ok := public.NativeTicketAudienceFromToken(tampered); ok {
			t.Fatalf("tampered token %q accepted as native ticket", tampered)
		}
	}
}

func TestNativeTypeIDsAndPermissionIsolation(t *testing.T) {
	t.Parallel()

	ticketID := public.NewNativeTicketID()
	if !strings.HasPrefix(ticketID.String(), "ntk_") {
		t.Fatalf("ticketID = %q, want ntk_ prefix", ticketID.String())
	}
	parsedTicket, err := public.ParseNativeTicketUUID(ticketID.String())
	if err != nil || parsedTicket != ticketID.UUID() {
		t.Fatalf("ParseNativeTicketUUID = (%s, %v), want %s", parsedTicket, err, ticketID.UUID())
	}
	if _, badErr := public.ParseNativeTicketUUID(public.NewSessionID().String()); badErr == nil {
		t.Fatal("expected mismatched prefix ses_ to fail ParseNativeTicketUUID")
	}

	authID := public.NewNativeAuthorizationID()
	if !strings.HasPrefix(authID.String(), "ndva_") {
		t.Fatalf("authID = %q, want ndva_ prefix", authID.String())
	}
	parsedAuth, err := public.ParseNativeAuthorizationUUID(authID.String())
	if err != nil || parsedAuth != authID.UUID() {
		t.Fatalf("ParseNativeAuthorizationUUID = (%s, %v), want %s", parsedAuth, err, authID.UUID())
	}

	// PermNativeSessionManage must NEVER be granted to any built-in tenant role.
	for _, role := range []public.Role{public.RoleOwner, public.RoleAdmin, public.RoleMember} {
		if slices.Contains(public.PermissionsForRole(role), public.PermNativeSessionManage) {
			t.Fatalf("role %s must not contain exclusive permission %s", role, public.PermNativeSessionManage)
		}
	}
}
