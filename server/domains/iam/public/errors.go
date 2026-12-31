package public

// Stable machine-readable error codes owned by the IAM domain.
const (
	// CodeInvalidInput indicates invalid caller parameters in IAM.
	CodeInvalidInput = "iam.invalid_input"
	// CodeEmailTaken indicates the normalized email address is already registered.
	CodeEmailTaken = "iam.email_taken"
	// CodeHandleTaken indicates the requested handle is already in use by another account.
	CodeHandleTaken = "iam.handle_taken"
	// CodeHandleReserved indicates the requested handle is reserved and cannot be claimed.
	CodeHandleReserved = "iam.handle_reserved"
	// CodeTenantSlugTaken indicates the requested tenant slug is already in use.
	CodeTenantSlugTaken = "iam.tenant_slug_taken"
	// CodeTenantNotFound indicates the target tenant does not exist.
	CodeTenantNotFound = "iam.tenant_not_found"
	// CodeUserNotFound indicates the target user does not exist.
	CodeUserNotFound = "iam.user_not_found"
	// CodeMemberAlreadyExists indicates the user already belongs to the tenant.
	CodeMemberAlreadyExists = "iam.member_already_exists"
	// CodeTenantLimitExceeded indicates the user has reached the maximum owned tenant quota.
	CodeTenantLimitExceeded = "iam.tenant_limit_exceeded"
	// CodeRegistrationDisabled indicates self-service signup is currently disabled.
	CodeRegistrationDisabled = "iam.registration_disabled"
	// CodeStoreFailed indicates an unexpected persistence failure in IAM.
	CodeStoreFailed = "iam.store_failed"
	// CodeMemberNotFound indicates the target tenant membership does not exist.
	CodeMemberNotFound = "iam.member_not_found"
	// CodeOTPChallengeNotFound indicates the email OTP challenge does not exist or expired.
	CodeOTPChallengeNotFound = "iam.otp_challenge_not_found"
	// CodeSessionNotFound indicates the requested session does not exist or is revoked.
	CodeSessionNotFound = "iam.session_not_found"
	// CodeTenantInvitationNotFound indicates the tenant invitation does not exist or is no longer actionable.
	CodeTenantInvitationNotFound = "iam.tenant_invitation_not_found"
	// CodeTenantInvitationAlreadyPending indicates an unexpired pending tenant invitation already exists for the email in the tenant.
	CodeTenantInvitationAlreadyPending = "iam.tenant_invitation_already_pending"
	// CodeTenantInvitationNotPending indicates the tenant invitation is not in PENDING state and cannot be resent.
	CodeTenantInvitationNotPending = "iam.tenant_invitation_not_pending"
	// CodeKeyNotFound indicates the requested machine credential does not exist.
	CodeKeyNotFound = "iam.key_not_found"
	// CodeKeyNotRotatable indicates the credential state does not permit rotation.
	CodeKeyNotRotatable = "iam.key_not_rotatable"
)

// Customer admission and lifecycle errors.
const (
	// CodeOTPInvalid indicates the submitted one-time code did not match.
	CodeOTPInvalid = "iam.otp_invalid"
	// CodeAdmissionDenied indicates signup admission policy rejected the caller.
	CodeAdmissionDenied = "iam.admission_denied"
	// CodeRateLimited indicates the operation exceeded its authentication rate limit.
	CodeRateLimited = "iam.rate_limited"
	// CodeRateLimiterUnavailable indicates the backing rate limiter could not be reached.
	CodeRateLimiterUnavailable = "iam.rate_limiter_unavailable"
	// CodeTenantForbidden indicates the caller lacks permission to act on the tenant.
	CodeTenantForbidden = "iam.tenant_forbidden"
	// CodeLastOwner indicates an action would leave the tenant without an active OWNER.
	CodeLastOwner = "iam.last_owner"
	// CodeUserInactive indicates the target user account is suspended or deleted.
	CodeUserInactive = "iam.user_inactive"
	// CodeSingleTenantMode indicates the operation is unavailable while the deployment runs in single-tenant mode.
	CodeSingleTenantMode = "iam.single_tenant_mode"
	// CodeAuthMethodDisabled indicates the requested authentication method is disabled by deployment configuration.
	CodeAuthMethodDisabled = "iam.auth_method_disabled"
	// CodeSignupInvitationInvalid indicates a presented signup invitation code is invalid, expired, exhausted, or unsupported.
	CodeSignupInvitationInvalid = "iam.signup_invitation_invalid"
	// CodeTenantInviteSignupDisabled indicates new-user registration via tenant invitations is currently disabled by admission policy.
	CodeTenantInviteSignupDisabled = "iam.tenant_invite_signup_disabled"
	// CodeWeakPassword indicates the submitted password does not meet minimum strength requirements.
	CodeWeakPassword = "iam.weak_password"
	// CodeInvalidCredentials indicates the submitted email or password failed authentication.
	CodeInvalidCredentials = "iam.invalid_credentials"
	// CodeInitialSetupAlreadyDone indicates initial single-tenant instance setup has already been completed.
	CodeInitialSetupAlreadyDone = "iam.initial_setup_already_done"
)

// Identity lifecycle, factor and assurance errors.
const (
	// CodeStepUpRequired indicates a recent multi-factor verification is required to proceed.
	CodeStepUpRequired = "iam.step_up_required"
	// CodeEmailChangeInvalid indicates the email change token or verification code is invalid.
	CodeEmailChangeInvalid = "iam.email_change_invalid"
	// CodeEmailUnavailable indicates the requested email address cannot be claimed.
	CodeEmailUnavailable = "iam.email_unavailable"
	// CodeEmailDeliveryUnavailable indicates an email-dependent flow cannot run because no outbound mailer is configured.
	CodeEmailDeliveryUnavailable = "iam.email_delivery_unavailable"
	// CodeTenantRestoreUnavailable indicates the tenant is outside its restoration grace window.
	CodeTenantRestoreUnavailable = "iam.tenant_restore_unavailable"
	// CodeTenantInvalidState indicates the tenant lifecycle state prohibits the operation.
	CodeTenantInvalidState = "iam.tenant_invalid_state"
	// CodeTenantNoActiveOwner indicates the tenant has no active OWNER member and cannot be unsuspended.
	CodeTenantNoActiveOwner = "iam.tenant_no_active_owner"
	// CodeUserInvalidState indicates the user lifecycle state prohibits the operation.
	CodeUserInvalidState = "iam.user_invalid_state"
	// CodeSoleOwnerMustTransferOrDeleteTenant indicates the user must transfer or delete owned tenants first.
	CodeSoleOwnerMustTransferOrDeleteTenant = "iam.sole_owner_must_transfer_or_delete_tenant"
	// CodePasskeyCloned indicates WebAuthn sign-count verification detected a cloned authenticator.
	CodePasskeyCloned = "iam.passkey_cloned" //nolint:gosec // Error code identifier, not a credential.
	// CodePasskeyInvalid indicates a WebAuthn assertion or registration payload failed verification.
	CodePasskeyInvalid = "iam.passkey_invalid"
	// CodePasskeyNotFound indicates the passkey credential does not exist.
	CodePasskeyNotFound = "iam.passkey_not_found"
	// CodePasskeyAlreadyRegistered indicates the WebAuthn credential ID is already bound.
	CodePasskeyAlreadyRegistered = "iam.passkey_already_registered" //nolint:gosec // Error code identifier, not a credential.
	// CodePasskeyLimitExceeded indicates the account has reached the maximum number of registered passkeys.
	CodePasskeyLimitExceeded = "iam.passkey_limit_exceeded"
	// CodeTOTPAlreadyEnabled indicates TOTP is already enrolled on the account.
	CodeTOTPAlreadyEnabled = "iam.totp_already_enabled"
	// CodeTOTPNotEnabled indicates the account has no active TOTP enrollment.
	CodeTOTPNotEnabled = "iam.totp_not_enabled"
	// CodeMFAInvalid indicates the submitted MFA verification response failed validation.
	CodeMFAInvalid = "iam.mfa_invalid"
	// CodeMFAExpired indicates the MFA verification ticket is missing, malformed, expired, exhausted, or revoked.
	CodeMFAExpired = "iam.mfa_expired"
	// CodeSignupTicketInvalid indicates the presented signup completion ticket is missing, malformed, expired, canceled, or already consumed.
	CodeSignupTicketInvalid = "iam.signup_ticket_invalid"
	// CodeLegalAcceptanceRequired indicates required legal agreements were missing or did not match current server document versions.
	CodeLegalAcceptanceRequired = "iam.legal_acceptance_required"
	// CodeAntiLockout indicates the operation would remove the caller's last login method.
	CodeAntiLockout = "iam.anti_lockout"
	// CodeAvatarUploadDisabled indicates avatar uploads and mutations are disabled because no avatar storage bucket is configured.
	CodeAvatarUploadDisabled = "iam.avatar_upload_disabled"
	// CodeAvatarInvalidImage indicates the submitted avatar payload is empty, unsupported, corrupt, or exceeds image dimension limits.
	CodeAvatarInvalidImage = "iam.avatar_invalid_image"
	// CodeAvatarTooLarge indicates the submitted avatar image exceeds the maximum allowed byte size.
	CodeAvatarTooLarge = "iam.avatar_too_large"
	// CodeAvatarNotFound indicates the requested avatar object does not exist or the path is invalid.
	CodeAvatarNotFound = "iam.avatar_not_found"
	// CodeNativeSessionRevoked indicates the parent native session has been revoked.
	CodeNativeSessionRevoked = "iam.native_session_revoked"
	// CodeNativeSessionExpired indicates the parent native session has expired.
	CodeNativeSessionExpired = "iam.native_session_expired"
	// CodeNativeContextGenerationMismatch indicates the caller's expected context_generation does not match the native session's current generation.
	CodeNativeContextGenerationMismatch = "iam.native_context_generation_mismatch"
	// CodeNativeLinkNotBound indicates the native session is not currently bound to a workspace link tenant.
	CodeNativeLinkNotBound = "iam.native_link_not_bound"
	// CodeNativeLinkCredentialInvalid indicates the requested workspace credential does not match an active binding for the native session.
	CodeNativeLinkCredentialInvalid = "iam.native_link_credential_invalid" //nolint:gosec // Error code identifier, not a credential.
	// CodeNativeLoginInvalidVerifier indicates the submitted PKCE verifier does not match the registered login challenge.
	CodeNativeLoginInvalidVerifier = "iam.native_login_invalid_verifier"
	// CodeNativeLoginNotPending indicates the native login authorization is no longer pending approval.
	CodeNativeLoginNotPending = "iam.native_login_not_pending"
)
