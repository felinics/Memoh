//! Bind each RPC by its full service and method. The operation name is a separate namespace.
use super::*;

pub(super) const PUSH: &str = "agentsession.v1.AgentPushService";

#[derive(PartialEq)]
pub(super) enum Rule {
    Parallel,
    Rescue,
    Guest,
    SignedOut,
    Empty,
    StreamOnly,
    Scoped,
    Aggregate,
    ChangesRoster,
    Authenticates,
    Credentials,
    Otp,
    Mfa,
    Passkey,
    Signup,
    EmailChange,
}

pub(super) type Binding = (&'static str, &'static str, &'static [Rule]);

pub(super) type Route = (&'static str, Binding);

/** Both directions share a single table. A page cannot look up an account command. */
macro_rules! routes {
    ($($table:ident { $($service:ident.$method:ident => $op:ident $([$($flag:ident),+])?,)+ })+) => {
        $(pub(super) const $table: &[Route] = &[
            $((stringify!($op), ($service, stringify!($method), &[$($(Rule::$flag),+)?])),)+
        ];)+

        fn route(service: &str, method: &str) -> Option<(&'static str, &'static [Rule])> {
            [$($table),+].into_iter().flatten()
                .find_map(|&(op, (s, m, flags))| (m == method && s == service).then_some((op, flags)))
        }
    }
}

pub(super) fn lookup(table: &[Route], op: &str) -> Option<Route> {
    table.iter().copied().find(|(name, _)| *name == op)
}

routes! {
    PAGE_RPC {
        PROVIDERS.ListProviders => providers [Aggregate],
        OBSERVATION.ListConversations => sessions,
        CHAT.UploadAttachment => uploadAttachment [Parallel],
        CHAT.GetAttachment => attachment,
    }
    CONVERSATION_RPC {
        CHAT.GetConversation => detail,
        CHAT.RenameConversation => renameSession,
        CHAT.SetConversationArchived => archiveSession,
        CHAT.DeleteConversation => deleteSession,
        CHAT.ForkConversation => fork,
        CHAT.RevertConversation => revert,
        CHAT.CancelPendingInput => cancelInput,
    }
    ACCOUNT_RPC {
        PUSH.RegisterPushDevice => registerPushDevice [Scoped, StreamOnly],
        PUSH.UnregisterPushDevice => unregisterPushDevice [Scoped, StreamOnly],
        SITE.GetSiteMeta => site [Guest, Empty],
        SITE.GetCliCatalog => cliCatalog [StreamOnly, Scoped],
        AUTH.Logout => logout [Guest, Empty],
        AUTH.SendEmailOTP => sendCode [SignedOut],
        AUTH.VerifyEmailOTP => verifyCode [SignedOut, Authenticates, Otp],
        AUTH.RegisterWithPassword => register [SignedOut, Authenticates],
        AUTH.BeginPasskeyLogin => beginPasskey [SignedOut, Empty],
        AUTH.FinishPasskeyLogin => finishPasskey [SignedOut, Authenticates, Passkey],
        AUTH.LoginWithPassword => login [SignedOut, Authenticates, Credentials],
        AUTH.VerifyMFAChallenge => verifyMfa [SignedOut, Authenticates, Otp, Mfa],
        AUTH.BeginPasskeyMFAChallenge => beginPasskeyMfa [SignedOut, Mfa],
        AUTH.FinishPasskeyMFAChallenge => finishPasskeyMfa [SignedOut, Authenticates, Mfa, Passkey],
        AUTH.CompleteSignup => completeSignup [SignedOut, Authenticates, Signup],
        AUTH.BeginGoogleOneTap => beginGoogle [SignedOut, Empty],
        AUTH.CompleteGoogleOneTap => finishGoogle [SignedOut, Authenticates, Credentials],
        AUTH.VerifyEmailMagicLink => magicLink [SignedOut, Authenticates, Otp],
        AUTH.GetPendingSignup => pendingSignup [Guest, Empty, Signup],
        AUTH.CancelPendingSignup => cancelSignup [Guest, Empty, Signup],
        AUTH.StartDeviceAuthorization => startDeviceAuth [Guest],
        AUTH.InspectDeviceAuthorization => inspectDeviceAuth [Parallel],
        AUTH.ApproveDeviceAuthorization => approveDeviceAuth,
        AUTH.DenyDeviceAuthorization => denyDeviceAuth,
        AUTH.PollDeviceToken => pollDeviceToken [Guest],
        ACCOUNT.GetMe => me [Empty],
        ACCOUNT.UpdateMyProfile => profile,
        ACCOUNT.UploadMyAvatar => uploadAvatar,
        ACCOUNT.DeleteMyAvatar => deleteAvatar [Empty],
        ACCOUNT.ListSessions => devices [Aggregate],
        ACCOUNT.RevokeSession => revokeDevice,
        ACCOUNT.RevokeOtherSessions => revokeOthers [Empty],
        ACCOUNT.GetMFAStatus => mfaStatus [Empty],
        ACCOUNT.SetLoginMFA => setLoginMfa [StreamOnly],
        ACCOUNT.CompleteLoginMFAWithRecoveryCode => completeLoginMfaWithRecoveryCode [StreamOnly, Mfa],
        ACCOUNT.BeginTOTPEnrollment => beginTotp [Empty],
        ACCOUNT.ConfirmTOTPEnrollment => confirmTotp [Mfa],
        ACCOUNT.DisableTOTP => disableTotp [Empty],
        ACCOUNT.BeginStepUp => beginStepUp,
        ACCOUNT.VerifyStepUp => verifyStepUp [Credentials, Otp, Mfa],
        ACCOUNT.ChangePassword => changePassword [Credentials],
        ACCOUNT.BeginPasskeyStepUp => beginPasskeyStepUp,
        ACCOUNT.FinishPasskeyStepUp => finishPasskeyStepUp [Mfa, Passkey],
        ACCOUNT.BeginPasskeyRegistration => beginPasskeyRegistration [Empty],
        ACCOUNT.FinishPasskeyRegistration => finishPasskeyRegistration [Passkey],
        ACCOUNT.ListPasskeys => passkeys,
        ACCOUNT.RenamePasskey => renamePasskey,
        ACCOUNT.DeletePasskey => deletePasskey,
        ACCOUNT.DeleteMyAccount => deleteAccount [Empty],
        ACCOUNT.BeginOAuthLink => beginOAuthLink,
        ACCOUNT.ListOAuthIdentities => identities,
        ACCOUNT.UnlinkOAuthIdentity => unlinkOAuth,
        ACCOUNT.RegenerateRecoveryCodes => regenerateCodes,
        ACCOUNT.BeginEmailChange => beginEmailChange,
        ACCOUNT.GetPendingEmailChange => pendingEmailChange,
        ACCOUNT.ConfirmEmailChange => confirmEmailChange [Otp, EmailChange],
        ACCOUNT.CancelEmailChange => cancelEmailChange [Guest, EmailChange],
        ACCOUNT.AbortPendingEmailChange => abortEmailChange,
        TENANT.ListMyTenants => tenants [Aggregate],
        TENANT.GetCurrentTenant => currentTenant [Scoped, Rescue],
        TENANT.CreateTenant => createTenant [ChangesRoster],
        TENANT.UpdateTenant => updateTenant [Scoped, ChangesRoster],
        TENANT.UploadTenantAvatar => tenantAvatar [Scoped],
        TENANT.DeleteTenantAvatar => removeTenantAvatar [Scoped],
        TENANT.ScheduleTenantDeletion => deleteTenant [Scoped, ChangesRoster],
        TENANT.RestoreTenant => restoreTenant [Scoped, ChangesRoster, Rescue],
        TENANT.LeaveTenant => leaveTenant [Scoped, ChangesRoster, Rescue],
        TENANT.TransferTenantOwnership => transferTenant [Scoped, ChangesRoster],
        TENANT.ListTenantMembers => members [Scoped, Aggregate],
        TENANT.UpdateTenantMemberRole => changeRole [Scoped],
        TENANT.RemoveTenantMember => removeMember [Scoped],
        TENANT.CreateTenantInvitation => invite [Scoped],
        TENANT.ListTenantInvitations => invitations [Scoped, Aggregate],
        TENANT.ResendTenantInvitation => resendInvite [Scoped],
        TENANT.RevokeTenantInvitation => revokeInvite [Scoped],
        TENANT.InspectTenantInvitation => inspectInvite [Guest, Parallel],
        TENANT.AcceptTenantInvitation => acceptInvite [ChangesRoster],
        TENANT.DeclineTenantInvitation => declineInvite,
        CREDENTIAL.GetGrantableScopes => grantableScopes,
        CREDENTIAL.CreateTenantAPIKey => createTenantKey [Scoped],
        CREDENTIAL.ListTenantAPIKeys => tenantKeys [Scoped],
        CREDENTIAL.RotateTenantAPIKey => rotateTenantKey [Scoped],
        CREDENTIAL.RevokeTenantAPIKey => revokeTenantKey [Scoped],
        CREDENTIAL.CreatePersonalAccessToken => createPersonalToken,
        CREDENTIAL.ListPersonalAccessTokens => personalTokens,
        CREDENTIAL.RotatePersonalAccessToken => rotatePersonalToken,
        CREDENTIAL.RevokePersonalAccessToken => revokePersonalToken [Guest],
        PROVIDERS.GetProvider => getProvider,
        PROVIDERS.GetModelCatalog => modelCatalog,
        PROVIDERS.CreateProvider => createProvider,
        PROVIDERS.UpdateProvider => updateProvider,
        PROVIDERS.DeleteProvider => deleteProvider,
        PROVIDERS.ProbeProvider => probeProvider [Parallel],
        PROVIDERS.ProbeAcpProvider => probeAcpProvider [StreamOnly, Parallel],
        PROVIDERS.ListAcpEnvironments => listAcpEnvironments [StreamOnly],
        PROVIDERS.TransferProviderScope => transferProviderScope [StreamOnly],
        PROVIDERS.GetAcpClientUsage => getAcpClientUsage [StreamOnly],
        PROVIDERS.RefreshModelCatalog => refreshCatalog,
    }
}

/** Site discovery and sign-out must work without a challenge, including after a rejection. */
pub(super) fn challenge_intent(service: &str, method: &str) -> Option<&'static str> {
    let (op, _) = route(service, method)?;
    (!matches!(op, "site" | "logout")).then_some(op)
}

pub(super) fn rules(service: &str, method: &str) -> &'static [Rule] {
    route(service, method).map_or(&[], |(_, rules)| rules)
}

pub(super) fn scoped(service: &str, rules: &[Rule]) -> bool {
    matches!(service, CHAT | OBSERVATION | PROVIDERS) || rules.contains(&Rule::Scoped)
}

/** Only the procedure that consumes the rejected proof can keep a session alive after a 401. */
pub(super) fn rejected_proof(request: &Pending, code: &str) -> bool {
    let proof = match code {
        "iam.otp_invalid" if request.method == "ConfirmTOTPEnrollment" => return true,
        "iam.invalid_credentials" => Rule::Credentials,
        "iam.otp_invalid" | "iam.otp_challenge_not_found" => Rule::Otp,
        "iam.mfa_invalid" | "iam.mfa_expired" => Rule::Mfa,
        "iam.passkey_invalid" | "iam.passkey_not_found" | "iam.passkey_cloned" => Rule::Passkey,
        "iam.signup_ticket_invalid" => Rule::Signup,
        "iam.email_change_invalid" => Rule::EmailChange,
        _ => return false,
    };
    request.rules.contains(&proof)
}

pub fn rpc_route(service: &str, method: &str) -> String {
    let Some(service) = service.strip_prefix("memoh.") else {
        return "null".into();
    };
    let Some((op, rules)) = route(service, method) else {
        return "null".into();
    };
    json!({
        "op": op,
        "tenant": scoped(service, rules),
        "aggregate": rules.contains(&Rule::Aggregate)
    })
    .to_string()
}
