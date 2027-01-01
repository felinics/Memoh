import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { BinaryWriter, WireType } from "@bufbuild/protobuf/wire";
import { MethodOptions_IdempotencyLevel } from "@bufbuild/protobuf/wkt";
import * as customerSdk from "../node_modules/.cache/api-sdk-test/index.js";
import * as internalSdk from "../node_modules/.cache/api-sdk-test/internal.js";
import * as errorTrackingSdk from "../node_modules/.cache/api-sdk-test/error-tracking.js";

const pkgRoot = join(dirname(fileURLToPath(import.meta.url)), "..");
const genMemohDir = join(pkgRoot, "src", "gen", "memoh");

// ReadOutput shares its short name with a customer RPC and is checked separately.
const workspaceOperationSchemas = [
  "WorkspaceCapabilities",
  "StartExecution",
  "InspectExecution",
  "StopExecution",
  "ApplyPatch",
].flatMap((method) => [`${method}RequestSchema`, `${method}ResponseSchema`]);

function walkGeneratedPbFiles(dir) {
  const out = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...walkGeneratedPbFiles(full));
    } else if (entry.name.endsWith("_pb.ts")) {
      out.push(full);
    }
  }
  return out.sort();
}

function parseGeneratedExports(filePath) {
  const src = readFileSync(filePath, "utf8");
  const runtime = [];
  const types = [];
  for (const line of src.split("\n")) {
    const match = line.match(/^export (const|type|enum) (\w+)/);
    if (!match || match[2].startsWith("file_")) {
      continue;
    }
    if (match[1] === "type") {
      types.push(match[2]);
    } else {
      runtime.push(match[2]);
    }
  }
  return { runtime, types };
}

function roundTrip(schema, value) {
  return fromBinary(schema, toBinary(schema, create(schema, value)));
}

test("only the customer stream service carries turn output and conversation subscriptions", () => {
  for (const service of [
    customerSdk.AgentChatService,
    customerSdk.AgentObservationService,
    customerSdk.AgentScheduleService,
  ]) {
    for (const method of Object.values(service.method)) {
      assert.equal(method.methodKind, "unary", method.name);
    }
  }
  const { method } = customerSdk.AgentStreamService;
  assert.deepEqual(Object.keys(method).sort(), ["observe", "watchTurn"]);
  for (const stream of Object.values(method)) {
    assert.equal(stream.idempotency, MethodOptions_IdempotencyLevel.NO_SIDE_EFFECTS);
  }
  assert.equal(method.watchTurn.input, customerSdk.WatchTurnRequestSchema);
  assert.equal(method.watchTurn.output, customerSdk.WatchTurnResponseSchema);
  assert.equal(method.observe.input, customerSdk.ObserveRequestSchema);
  assert.equal(method.observe.output, customerSdk.ObserveResponseSchema);
});

test("chat admits inputs once and watches command results separately", () => {
  const { submitControl } = customerSdk.AgentChatService.method;
  const { watchTurn } = customerSdk.AgentStreamService.method;
  assert.equal(submitControl.methodKind, "unary");
  assert.equal(watchTurn.methodKind, "server_streaming");
  assert.equal("watchTurn" in customerSdk.AgentChatService.method, false);
  assert.equal("runTurn" in customerSdk.AgentChatService.method, false);
  const ids = { conversationId: "conversation", messageId: "message" };
  const input = create(customerSdk.ChatInputSchema, { text: "next" });
  const decoded = roundTrip(submitControl.input, { ...ids, action: { case: "input", value: input } });
  assert.deepEqual(decoded.action, { case: "input", value: input });
  const receipt = create(submitControl.output, ids);
  assert.equal(receipt.conversationId, ids.conversationId);
  assert.equal(receipt.messageId, ids.messageId);
  for (const event of [
    { case: "controlApplied", value: create(customerSdk.ControlAppliedSchema) },
    { case: "completedTurnClock", value: 9007199254740993n },
  ]) {
    assert.deepEqual(roundTrip(watchTurn.output, { event }).event, event);
  }
});

test("history, one-shot reads and subscriptions share the full conversation state", () => {
  const state = create(customerSdk.ConversationStateSchema, {
    conversationId: "conversation",
    headCommitIndex: 7n,
    turnOpen: true,
    canAppend: true,
    settings: { model: "chosen" },
    latestUsage: { inputTokens: 0n },
  });
  const { getConversationState } = customerSdk.AgentObservationService.method;
  const { observe } = customerSdk.AgentStreamService.method;
  assert.equal(observe.methodKind, "server_streaming");
  assert.equal("observe" in customerSdk.AgentObservationService.method, false);
  const { getConversation } = customerSdk.AgentChatService.method;
  for (const { output } of [getConversation, getConversationState, observe]) {
    assert.deepEqual(roundTrip(output, { state }).state, state, output.typeName);
  }
});

test("agentsession directory waiting flag, tool timeout_at, and target_turn round-trip with backward compatibility", () => {
  const summary = create(customerSdk.ConversationSummarySchema, {
    conversationId: "conv-wait",
    preview: "Wait for approval",
    turnClock: 5n,
    turnOpen: false,
    waiting: true,
  });
  const decodedSummary = fromBinary(
    customerSdk.ConversationSummarySchema,
    toBinary(customerSdk.ConversationSummarySchema, summary),
  );
  assert.equal(decodedSummary.waiting, true);
  assert.equal(decodedSummary.turnOpen, false);
  assert.equal(decodedSummary.turnClock, 5n);

  // Legacy wire payload omitting field 7 (waiting) decodes with waiting === false.
  const legacySummary = fromBinary(
    customerSdk.ConversationSummarySchema,
    toBinary(
      customerSdk.ConversationSummarySchema,
      create(customerSdk.ConversationSummarySchema, {
        conversationId: "conv-legacy",
        turnClock: 2n,
        turnOpen: false,
      }),
    ),
  );
  assert.equal(legacySummary.waiting, false);

  const timeoutAt = { seconds: 1766678400n, nanos: 123456789 };
  const tool = create(customerSdk.ChatToolSchema, {
    instanceId: "inst-wait-1",
    name: "await_event",
    argumentsJson: '{"events":["ask:1:answered"],"message":"wait","timeout":60}',
    timeoutAt,
  });
  const decodedTool = fromBinary(customerSdk.ChatToolSchema, toBinary(customerSdk.ChatToolSchema, tool));
  assert.equal(decodedTool.instanceId, "inst-wait-1");
  assert.equal(decodedTool.timeoutAt?.seconds, timeoutAt.seconds);
  assert.equal(decodedTool.timeoutAt?.nanos, timeoutAt.nanos);

  // Legacy wire payload omitting field 6 (timeout_at) decodes with timeoutAt === undefined.
  const legacyTool = fromBinary(
    customerSdk.ChatToolSchema,
    toBinary(
      customerSdk.ChatToolSchema,
      create(customerSdk.ChatToolSchema, {
        instanceId: "inst-legacy",
        name: "await_event",
        argumentsJson: '{"message":"wait","timeout":30}',
      }),
    ),
  );
  assert.equal(legacyTool.timeoutAt, undefined);

  const stopReq = create(customerSdk.StopTurnRequestSchema, {
    conversationId: "conv-wait",
    targetTurn: create(customerSdk.SessionTurnTargetSchema, {
      revertClock: 3n,
      turnClock: 7n,
    }),
  });
  const decodedStop = fromBinary(
    customerSdk.StopTurnRequestSchema,
    toBinary(customerSdk.StopTurnRequestSchema, stopReq),
  );
  assert.equal(decodedStop.conversationId, "conv-wait");
  assert.equal(decodedStop.targetTurn?.revertClock, 3n);
  assert.equal(decodedStop.targetTurn?.turnClock, 7n);
});

test("customer barrel exposes only public/customer services and omits Admin/Internal/Template/legacy services", () => {
  assert.ok(customerSdk.SiteService?.method?.getSiteMeta);
  assert.ok(customerSdk.AuthService?.method?.sendEmailOTP);
  assert.ok(customerSdk.AuthService?.method?.registerWithPassword);
  assert.ok(customerSdk.AuthService?.method?.loginWithPassword);
  assert.ok(customerSdk.AuthService?.method?.pollDeviceToken);
  assert.ok(customerSdk.NativeSessionService?.method?.startNativeLogin);
  assert.ok(customerSdk.NativeSessionService?.method?.inspectNativeLogin);
  assert.ok(customerSdk.NativeSessionService?.method?.approveNativeLogin);
  assert.ok(customerSdk.NativeSessionService?.method?.denyNativeLogin);
  assert.ok(customerSdk.NativeSessionService?.method?.pollNativeLogin);
  assert.ok(customerSdk.NativeSessionService?.method?.issueNativeTicket);
  assert.ok(customerSdk.NativeSessionService?.method?.switchNativeTeam);
  assert.ok(customerSdk.NativeSessionService?.method?.revokeNativeSession);
  assert.ok(customerSdk.WorkspaceNativeBindingService?.method?.bindWorkspaceNativeSession);
  assert.ok(customerSdk.WorkspaceNativeBindingService?.method?.getWorkspaceNativeBinding);
  assert.ok(customerSdk.WorkspaceNativeBindingService?.method?.revokeWorkspaceNativeBinding);
  assert.ok(customerSdk.WorkspacePairingService?.method?.createConnectToken);
  assert.ok(customerSdk.WorkspacePairingService?.method?.getConnectStatus);
  assert.ok(customerSdk.WorkspacePairingService?.method?.redeemWorkspaceEnrollment);
  assert.ok(customerSdk.WorkspacePairingService?.method?.getWorkspaceEnrollmentReceipt);
  assert.ok(customerSdk.AccountService?.method?.getMe);
  assert.ok(customerSdk.AccountService?.method?.uploadMyAvatar);
  assert.ok(customerSdk.AccountService?.method?.deleteMyAvatar);
  assert.ok(customerSdk.AccountService?.method?.changePassword);
  assert.ok(customerSdk.AccountService?.method?.getPendingEmailChange);
  assert.ok(customerSdk.TenantService?.method?.getCurrentTenant);
  assert.ok(customerSdk.TenantService?.method?.updateTenant);
  assert.ok(customerSdk.TenantService?.method?.uploadTenantAvatar);
  assert.ok(customerSdk.TenantService?.method?.deleteTenantAvatar);
  assert.ok(customerSdk.TenantService?.method?.inspectTenantInvitation);
  assert.ok(customerSdk.TenantService?.method?.acceptTenantInvitation);
  assert.ok(customerSdk.TenantService?.method?.declineTenantInvitation);
  assert.ok(customerSdk.CredentialService?.method?.getGrantableScopes);
  assert.ok(customerSdk.CredentialService?.method?.createTenantAPIKey);
  assert.ok(customerSdk.CredentialService?.method?.createPersonalAccessToken);
  assert.ok(customerSdk.CredentialKind);
  assert.ok(customerSdk.CredentialKindSchema);
  assert.ok(customerSdk.GetGrantableScopesRequestSchema);
  assert.ok(customerSdk.GetGrantableScopesResponseSchema);
  assert.equal(customerSdk.CredentialKind.UNSPECIFIED, 0);
  assert.equal(customerSdk.CredentialKind.TENANT_API_KEY, 1);
  assert.equal(customerSdk.CredentialKind.PERSONAL_ACCESS_TOKEN, 2);
  assert.ok(customerSdk.NotificationService?.method?.getUnreadCount);
  assert.ok(customerSdk.NotificationService?.method?.listInboxItems);
  assert.ok(customerSdk.NotificationService?.method?.markInboxItemRead);
  assert.ok(customerSdk.NotificationService?.method?.markAllInboxRead);
  assert.ok(customerSdk.NotificationService?.method?.deleteInboxItem);
  assert.ok(customerSdk.NotificationService?.method?.getPreferences);
  assert.ok(customerSdk.NotificationService?.method?.updatePreferences);
  assert.ok(customerSdk.NotificationService?.method?.resetPreferences);
  assert.ok(customerSdk.UserSchema);
  const sampleUser = create(customerSdk.UserSchema, {
    id: "usr_1",
    email: "ada@example.test",
    displayName: "Ada",
    handle: "ada",
  });
  assert.equal(sampleUser.handle, "ada");
  const sampleMember = create(customerSdk.TenantMemberSchema, {
    userId: "usr_1",
    handle: "ada",
  });
  assert.equal(sampleMember.handle, "ada");
  const profilePatch = create(customerSdk.UpdateMyProfileRequestSchema, {
    displayName: "Ada",
    handle: "ada",
  });
  assert.equal(profilePatch.handle, "ada");
  assert.ok(customerSdk.PendingEmailChangeSchema);
  assert.ok(customerSdk.AuthOutcome);
  assert.ok(customerSdk.AuthOutcomeSchema);
  assert.ok(customerSdk.InvitationDeliveryMode);
  assert.ok(customerSdk.InvitationDeliveryModeSchema);
  assert.ok(customerSdk.InspectTenantInvitationRequestSchema);
  assert.ok(customerSdk.AcceptTenantInvitationRequestSchema);
  assert.ok(customerSdk.DeclineTenantInvitationRequestSchema);
  assert.ok(customerSdk.RegisterWithPasswordRequestSchema);
  assert.ok(customerSdk.RegisterWithPasswordResponseSchema);
  assert.ok(customerSdk.LoginWithPasswordRequestSchema);
  assert.ok(customerSdk.LoginWithPasswordResponseSchema);
  assert.ok(customerSdk.ChangePasswordRequestSchema);
  assert.ok(customerSdk.ChangePasswordResponseSchema);
  assert.ok(customerSdk.UploadMyAvatarRequestSchema);
  assert.ok(customerSdk.UploadMyAvatarResponseSchema);
  assert.ok(customerSdk.DeleteMyAvatarRequestSchema);
  assert.ok(customerSdk.DeleteMyAvatarResponseSchema);
  assert.ok(customerSdk.UploadTenantAvatarRequestSchema);
  assert.ok(customerSdk.UploadTenantAvatarResponseSchema);
  assert.ok(customerSdk.DeleteTenantAvatarRequestSchema);
  assert.ok(customerSdk.DeleteTenantAvatarResponseSchema);
  assert.ok(customerSdk.InboxItemSchema);
  assert.ok(customerSdk.ChannelPreferenceSchema);
  assert.ok(customerSdk.CategoryPreferenceSchema);
  assert.ok(customerSdk.ChannelPreferencePatchSchema);
  assert.ok(customerSdk.Severity);
  assert.ok(customerSdk.ReadStateFilter);
  assert.ok(customerSdk.OptOutPolicy);
  assert.ok(customerSdk.SiteCapabilitiesSchema);
  assert.ok(customerSdk.TenancyMode);
  assert.ok(customerSdk.TenancyModeSchema);
  assert.ok(customerSdk.SortDirection);
  assert.ok(customerSdk.SortDirectionSchema);

  // Verify AIP-158 bidirectional pagination schemas and shared SortDirection enum.
  assert.equal(customerSdk.SortDirection.UNSPECIFIED, 0);
  assert.equal(customerSdk.SortDirection.ASC, 1);
  assert.equal(customerSdk.SortDirection.DESC, 2);

  const sessionsReq = create(customerSdk.ListSessionsRequestSchema, {
    pageSize: 25,
    pageToken: "tok-1",
  });
  const sessionsResp = create(customerSdk.ListSessionsResponseSchema, {
    nextPageToken: "tok-2",
    prevPageToken: "tok-0",
  });
  assert.equal(sessionsReq.pageSize, 25);
  assert.equal(sessionsReq.pageToken, "tok-1");
  assert.equal(sessionsResp.nextPageToken, "tok-2");
  assert.equal(sessionsResp.prevPageToken, "tok-0");
  assert.equal("limit" in sessionsReq, false);

  const passkeysReq = create(customerSdk.ListPasskeysRequestSchema, {});
  const passkeysResp = create(customerSdk.ListPasskeysResponseSchema, {});
  assert.equal("pageSize" in passkeysReq, false);
  assert.equal("pageToken" in passkeysReq, false);
  assert.equal("nextPageToken" in passkeysResp, false);
  assert.equal("prevPageToken" in passkeysResp, false);

  // Verify open-core site capability fields, password/invitation schemas, and 4NF channel preference schemas.
  assert.equal(customerSdk.TenancyMode.UNSPECIFIED, 0);
  assert.equal(customerSdk.TenancyMode.SINGLE, 1);
  assert.equal(customerSdk.TenancyMode.MULTI, 2);
  assert.equal(customerSdk.InvitationDeliveryMode.UNSPECIFIED, 0);
  assert.equal(customerSdk.InvitationDeliveryMode.EMAIL, 1);
  assert.equal(customerSdk.InvitationDeliveryMode.MANUAL_LINK, 2);

  const caps = create(customerSdk.SiteCapabilitiesSchema, {
    openSignup: false,
    waitlistEnabled: false,
    allowTenantInviteSignup: true,
    features: ["iam", "notifications"],
    tenancyMode: customerSdk.TenancyMode.SINGLE,
    needsInitialSetup: true,
  });
  assert.equal(caps.openSignup, false);
  assert.equal(caps.waitlistEnabled, false);
  assert.equal(caps.allowTenantInviteSignup, true);
  assert.deepEqual(caps.features, ["iam", "notifications"]);
  assert.equal(caps.tenancyMode, customerSdk.TenancyMode.SINGLE);
  assert.equal(caps.needsInitialSetup, true);
  assert.equal("admissionMode" in caps, false);
  assert.equal("billingEnabled" in caps, false);

  const inviteResp = create(customerSdk.CreateTenantInvitationResponseSchema, {
    deliveryMode: customerSdk.InvitationDeliveryMode.MANUAL_LINK,
    manualInvitePath: "/invite?token=demo",
  });
  assert.equal(inviteResp.deliveryMode, customerSdk.InvitationDeliveryMode.MANUAL_LINK);
  assert.equal(inviteResp.manualInvitePath, "/invite?token=demo");

  const resendResp = create(customerSdk.ResendTenantInvitationResponseSchema, {
    deliveryMode: customerSdk.InvitationDeliveryMode.EMAIL,
    manualInvitePath: "",
  });
  assert.equal(resendResp.deliveryMode, customerSdk.InvitationDeliveryMode.EMAIL);
  assert.equal(resendResp.manualInvitePath, "");

  const inspectInvReq = create(customerSdk.InspectTenantInvitationRequestSchema, {
    token: "mc_tinv_demo",
  });
  assert.equal(inspectInvReq.token, "mc_tinv_demo");

  const acceptInvReq = create(customerSdk.AcceptTenantInvitationRequestSchema, {
    token: "mc_tinv_demo",
  });
  assert.equal(acceptInvReq.token, "mc_tinv_demo");

  const declineInvReq = create(customerSdk.DeclineTenantInvitationRequestSchema, {
    token: "mc_tinv_demo",
  });
  assert.equal(declineInvReq.token, "mc_tinv_demo");

  const regReq = create(customerSdk.RegisterWithPasswordRequestSchema, {
    email: "owner@example.test",
    password: "correct-horse-battery-staple",
    displayName: "Owner",
    tenantInvitationToken: "mc_tinv_demo",
    signupInviteCode: "mc_sinv_demo",
    locale: "en-US",
    tenantDisplayName: "Acme Tenant",
  });
  assert.equal(regReq.email, "owner@example.test");
  assert.equal(regReq.tenantInvitationToken, "mc_tinv_demo");
  assert.equal(regReq.signupInviteCode, "mc_sinv_demo");
  assert.equal(regReq.tenantDisplayName, "Acme Tenant");

  const regResp = create(customerSdk.RegisterWithPasswordResponseSchema, {
    outcome: customerSdk.AuthOutcome.AUTHENTICATED,
    activeTenantId: "tenant-1",
  });
  assert.equal(regResp.outcome, customerSdk.AuthOutcome.AUTHENTICATED);
  assert.equal(regResp.activeTenantId, "tenant-1");

  const loginReq = create(customerSdk.LoginWithPasswordRequestSchema, {
    email: "owner@example.test",
    password: "correct-horse-battery-staple",
  });
  assert.equal(loginReq.email, "owner@example.test");

  const loginResp = create(customerSdk.LoginWithPasswordResponseSchema, {
    outcome: customerSdk.AuthOutcome.MFA_REQUIRED,
    mfaTicket: "mfa-ticket-1",
    mfaMethods: ["totp", "passkey"],
  });
  assert.equal(loginResp.outcome, customerSdk.AuthOutcome.MFA_REQUIRED);
  assert.equal(loginResp.mfaTicket, "mfa-ticket-1");
  assert.deepEqual(loginResp.mfaMethods, ["totp", "passkey"]);

  const changePwdReq = create(customerSdk.ChangePasswordRequestSchema, {
    currentPassword: "old-password-value",
    newPassword: "new-password-value",
    revokeOtherSessions: true,
  });
  assert.equal(changePwdReq.currentPassword, "old-password-value");
  assert.equal(changePwdReq.newPassword, "new-password-value");
  assert.equal(changePwdReq.revokeOtherSessions, true);

  const initialPwdReq = create(customerSdk.ChangePasswordRequestSchema, {
    newPassword: "first-password-value",
    revokeOtherSessions: false,
  });
  assert.equal(initialPwdReq.currentPassword, undefined);

  const mfaStatus = create(customerSdk.GetMFAStatusResponseSchema, {
    totpEnabled: true,
    passkeyCount: 1,
    recoveryCodesRemaining: 8,
    hasPassword: true,
    loginMfaEnabled: true,
  });
  assert.equal(mfaStatus.hasPassword, true);
  assert.equal(mfaStatus.loginMfaEnabled, true);

  const finishPasskeyReq = create(customerSdk.FinishPasskeyRegistrationRequestSchema, {
    challengeId: "chg-1",
    nickname: "My Laptop",
    credentialCreationResponseJson: "{}",
    requireLoginMfa: false,
  });
  assert.equal(finishPasskeyReq.requireLoginMfa, false);

  const setLoginMfaReq = create(customerSdk.SetLoginMFARequestSchema, {
    enabled: true,
  });
  assert.equal(setLoginMfaReq.enabled, true);

  const setLoginMfaResp = create(customerSdk.SetLoginMFAResponseSchema, {
    recoveryCodes: ["AAAA-BBBB-CCCC-DDDD"],
  });
  assert.deepEqual(setLoginMfaResp.recoveryCodes, ["AAAA-BBBB-CCCC-DDDD"]);

  const completeRecoveryReq = create(customerSdk.CompleteLoginMFAWithRecoveryCodeRequestSchema, {
    recoveryCode: "AAAA-BBBB-CCCC-DDDD",
  });
  assert.equal(completeRecoveryReq.recoveryCode, "AAAA-BBBB-CCCC-DDDD");

  const completeRecoveryResp = create(customerSdk.CompleteLoginMFAWithRecoveryCodeResponseSchema, {
    recoveryCodesRemaining: 9,
  });
  assert.equal(completeRecoveryResp.recoveryCodesRemaining, 9);

  const stepUpReq = create(customerSdk.VerifyStepUpRequestSchema, {
    challengeId: "chg-1",
    password: "correct-horse-battery-staple",
  });
  assert.equal(stepUpReq.password, "correct-horse-battery-staple");

  const pref = create(customerSdk.CategoryPreferenceSchema, {
    category: "security",
    optOutPolicy: customerSdk.OptOutPolicy.REQUIRED,
    channels: [
      create(customerSdk.ChannelPreferenceSchema, {
        channel: "in_app",
        enabled: true,
        defaultEnabled: true,
        inherited: true,
      }),
    ],
  });
  assert.equal(pref.category, "security");
  assert.equal(pref.optOutPolicy, customerSdk.OptOutPolicy.REQUIRED);
  assert.equal(pref.channels.length, 1);
  assert.equal(pref.channels[0].channel, "in_app");

  const togglePatch = create(customerSdk.ChannelPreferencePatchSchema, {
    category: "account",
    channel: "in_app",
    action: { case: "enabled", value: false },
  });
  assert.equal(togglePatch.action.case, "enabled");
  assert.equal(togglePatch.action.value, false);

  const resetPatch = create(customerSdk.ChannelPreferencePatchSchema, {
    category: "account",
    channel: "in_app",
    action: { case: "resetToDefault", value: true },
  });
  assert.equal(resetPatch.action.case, "resetToDefault");
  assert.equal(resetPatch.action.value, true);

  const exportedKeys = Object.keys(customerSdk);
  for (const forbidden of [
    "AdmissionMode",
    "AdmissionModeSchema",
    "IAMService",
    "NotificationsService",
    "StaffService",
    "AuthzService",
    "EventIngressService",
    "WorkspaceOperationsService",
    ...workspaceOperationSchemas,
    "AdminIAMService",
    "AdminAccountService",
    "AdminAuthService",
    "AdminStaffService",
    "AdminTenantService",
    "AdminNotificationService",
    "AdminNotificationsService",
    "LinkService",
    "CliRequestSchema",
    "CliResponseSchema",
    "ProcessService",
    "OutputChannel",
    "OutputChannelSchema",
    "PipeModeSchema",
    "TerminalSizeSchema",
    "CloseStdinRequestSchema",
    "CloseStdinResponseSchema",
    "TerminalOpenSchema",
    "TerminalReadySchema",
    "ConnectTerminalRequestSchema",
    "ConnectTerminalResponseSchema",
    "CreateWorkspaceRequestSchema",
    "CreateWorkspaceResponseSchema",
    "ProcessResult",
    "ProcessResultSchema",
    "InputOutcome",
    "InputOutcomeSchema",
    "ReadPtyViewerRequestSchema",
    "ReadPtyViewerResponseSchema",
    "UpdatePtyViewerRequestSchema",
    "UpdatePtyViewerResponseSchema",
    "InternalIAMService",
    "InternalCredentialService",
    "TemplateService",
    "AdminTemplateService",
    "StaffUserSchema",
    "AuthSecurityEventSchema",
    "WaitlistEntrySchema",
    "AnnouncementSchema",
    "LocalizedAnnouncementTextSchema",
    "NotificationPreferenceSchema",
    "PreferenceCategoryMetaSchema",
    "PreferencePatchSchema",
    "ListActiveAnnouncementsRequestSchema",
    "DismissAnnouncementRequestSchema",
    "DeliveryRecordSchema",
    "SuppressionSchema",
    "SubmitWaitlistRequestSchema",
    "SubmitWaitlistResponseSchema",
    "ResolveAccessRequestSchema",
    "ResolveAccessResponseSchema",
    "GetTenantLifecycleStateRequestSchema",
    "GetTenantLifecycleStateResponseSchema",
    "GetUserLifecycleStateRequestSchema",
    "GetUserLifecycleStateResponseSchema",
    "DeliverRequestSchema",
    "DeliverResponseSchema",
    "EventScope",
    "EventScopeSchema",
    "MachineCredentialService",
    "WorkspaceCredentialSchema",
    "IssueWorkspaceCredentialRequestSchema",
    "IssueWorkspaceCredentialResponseSchema",
    "GetWorkspaceCredentialRequestSchema",
    "GetWorkspaceCredentialResponseSchema",
    "RevokeWorkspaceCredentialRequestSchema",
    "RevokeWorkspaceCredentialResponseSchema",
    "RedeemConnectTokenRequestSchema",
    "RedeemConnectTokenResponseSchema",
  ]) {
    assert.equal(forbidden in customerSdk, false, `customer barrel must not expose ${forbidden}`);
  }

  const exportedServices = exportedKeys.filter((k) => /Service$/.test(k)).sort();
  assert.deepEqual(exportedServices, [
    "AccountService",
    "AgentChatService",
    "AgentObservationService",
    "AgentPushService",
    "AgentScheduleService",
    "AgentStreamService",
    "AuthService",
    "CredentialService",
    "ExecutionService",
    "LlmProviderService",
    "McpService",
    "NativeSessionService",
    "NotificationService",
    "ProcessControlService",
    "SiteService",
    "TenantService",
    "ToolService",
    "WorkspaceNativeBindingService",
    "WorkspacePairingService",
    "WorkspaceService",
  ]);
  assert.deepEqual(
    exportedServices.map((k) => customerSdk[k].typeName),
    [
      "memoh.iam.v1.AccountService",
      "memoh.agentsession.v1.AgentChatService",
      "memoh.agentsession.v1.AgentObservationService",
      "memoh.agentsession.v1.AgentPushService",
      "memoh.agentsession.v1.AgentScheduleService",
      "memoh.agentsession.v1.AgentStreamService",
      "memoh.iam.v1.AuthService",
      "memoh.iam.v1.CredentialService",
      "memoh.workspace.v1.ExecutionService",
    "memoh.llmrequests.v1.LlmProviderService",
    "memoh.agentsession.v1.McpService",
      "memoh.iam.v1.NativeSessionService",
    "memoh.notifications.v1.NotificationService",
      "memoh.workspace.v1.ProcessControlService",
      "memoh.site.v1.SiteService",
      "memoh.iam.v1.TenantService",
      "memoh.workspace.v1.ToolService",
      "memoh.workspace.v1.WorkspaceNativeBindingService",
      "memoh.workspace.v1.WorkspacePairingService",
      "memoh.workspace.v1.WorkspaceService",
    ],
  );

  assert.equal(customerSdk.ReadOutputRequestSchema.typeName, "memoh.workspace.v1.ReadOutputRequest");
  assert.equal(customerSdk.ReadOutputResponseSchema.typeName, "memoh.workspace.v1.ReadOutputResponse");
  // Customer descriptors must not expose staff or server-to-server contracts.
  const leakedSchemas = exportedKeys
    .filter((k) => /Schema$/.test(k))
    .filter((k) => /\.(admin|authz|ingress|operations)\./.test(customerSdk[k]?.typeName ?? ""));
  assert.deepEqual(leakedSchemas, []);

  assert.equal(existsSync(join(genMemohDir, "workspace", "operations")), false);
  assert.equal(existsSync(join(genMemohDir, "workspace", "link")), false);
  assert.equal(existsSync(join(genMemohDir, "workspace", "forwarding")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "template")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "template")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "iam", "admin")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "notifications", "admin")), false);
});

const executionKey = {
  workspaceId: "wks_01h455vb4pex5vsknk084sn02p",
  executionId: "exec_01h455vb4pex5vsknk084sn02q",
};

test("execution discovery exposes only read-only recent projections and preserves absent evidence", () => {
  const { ExecutionService, ExecutionSchema, ExecutionPhase, ExecutionExitKind, ExecutionTerminationReason } = customerSdk;
  assert.deepEqual(Object.keys(ExecutionService.method).sort(), ["getExecution", "listExecutions"]);
  const { getExecution, listExecutions } = ExecutionService.method;
  for (const method of [getExecution, listExecutions]) {
    assert.equal(method.methodKind, "unary");
    assert.equal(method.idempotency, MethodOptions_IdempotencyLevel.NO_SIDE_EFFECTS);
  }
  assert.equal(getExecution.input, customerSdk.GetExecutionRequestSchema);
  assert.equal(getExecution.output, customerSdk.GetExecutionResponseSchema);
  assert.equal(listExecutions.input, customerSdk.ListExecutionsRequestSchema);
  assert.equal(listExecutions.output, customerSdk.ListExecutionsResponseSchema);
  assert.equal(getExecution.output.field.execution.message, ExecutionSchema);
  assert.equal(listExecutions.output.field.items.message, ExecutionSchema);
  assert.deepEqual(Object.keys(ExecutionSchema.field).sort(), [
    "accessRevoked", "createdAt", "displayName", "executionId", "exitCode", "exitKind", "finishedAt", "initiatorId",
    "phase", "signal", "terminationReason", "workspaceId",
  ]);
  assert.equal(ExecutionSchema.field.displayName.number, 14);
  assert.equal(ExecutionSchema.fields.some((field) => field.number === 7 || field.number === 15), false);
  const [pending, exited] = roundTrip(listExecutions.output, {
    items: [
      { ...executionKey, phase: ExecutionPhase.START_UNCONFIRMED },
      { phase: ExecutionPhase.FINISHED, exitKind: ExecutionExitKind.EXIT, exitCode: 0, displayName: "Build" },
    ],
  }).items;
  assert.partialDeepStrictEqual(pending, executionKey);
  assert.equal(pending.displayName, undefined);
  assert.equal(pending.initiatorId, undefined);
  assert.equal(pending.exitCode, undefined);
  assert.equal(pending.signal, undefined);
  assert.equal(pending.finishedAt, undefined);
  assert.equal(pending.terminationReason, ExecutionTerminationReason.UNSPECIFIED);
  assert.equal(exited.exitCode, 0);
  assert.equal(exited.exitKind, ExecutionExitKind.EXIT);
  assert.equal(exited.displayName, "Build");
});

test("spawn, catalog, and process operations share one execution ID and single script", () => {
  const { listExecutions, getExecution } = customerSdk.ExecutionService.method;
  const { spawnProcess, getProcess, killProcess, readOutput, sendInput } =
    customerSdk.ProcessControlService.method;

  assert.equal(spawnProcess.input.field.executionId, undefined);
  assert.deepEqual(Object.keys(spawnProcess.input.field).sort(), [
    "dir", "displayName", "env", "executor", "script", "timeoutNanos", "tty", "workspaceId",
  ]);
  assert.equal(spawnProcess.input.fields.some((field) => [2, 6, 7, 8].includes(field.number)), false);
  assert.equal(spawnProcess.input.field.displayName.number, 9);
  assert.equal(spawnProcess.input.field.script.number, 10);
  const spawnReq = roundTrip(spawnProcess.input, { script: "echo hi", displayName: "Build" });
  assert.equal(spawnReq.displayName, "Build");
  assert.equal(spawnReq.script, "echo hi");
  assert.equal(spawnReq.tty, false);
  assert.equal(roundTrip(spawnProcess.input, { script: "top", tty: true }).tty, true);
  assert.equal(roundTrip(sendInput.input, { closeStdin: true }).closeStdin, true);
  const { STDOUT, STDERR, TERMINAL } = customerSdk.OutputStream;
  assert.deepEqual([STDOUT, STDERR, TERMINAL], [1, 2, 3]);
  const segments = [{ stream: STDOUT, length: 3 }, { stream: STDERR, length: 2 }];
  assert.partialDeepStrictEqual(roundTrip(readOutput.output, { segments }), { segments });
  assert.equal(roundTrip(spawnProcess.input, {}).displayName, undefined);
  const spawn = roundTrip(spawnProcess.output, { process: executionKey, outcome: customerSdk.OperationOutcome.UNKNOWN });
  assert.equal(spawn.outcome, customerSdk.OperationOutcome.UNKNOWN);
  assert.partialDeepStrictEqual(spawn.process, executionKey);
  const list = roundTrip(listExecutions.input, { workspaceId: spawn.process.workspaceId, pageToken: "next" });
  assert.equal(list.workspaceId, executionKey.workspaceId);
  assert.equal(list.pageToken, "next");
  const [item] = roundTrip(listExecutions.output, { items: [executionKey] }).items;
  const key = { workspaceId: list.workspaceId, executionId: item.executionId };
  assert.deepEqual(key, executionKey);
  const detail = roundTrip(getExecution.output, { execution: item });
  assert.deepEqual(detail.execution, item);

  for (const { input } of [getExecution, getProcess, killProcess, readOutput, sendInput]) {
    assert.equal(input.field.executionId.name, "execution_id");
    assert.partialDeepStrictEqual(roundTrip(input, key), executionKey);
  }
  assert.deepEqual(Object.keys(customerSdk.ProcessSchema.field).sort(), [
    "accessRevokedAt", "canInput", "createdAt", "executionId", "outcome", "workspaceId",
  ]);
  assert.equal(customerSdk.ProcessSchema.field.canInput.number, 16);
  assert.equal(customerSdk.ProcessSchema.fields.some((field) => field.number === 4 || field.number === 12), false);
  for (const { output } of [spawnProcess, getProcess, killProcess]) {
    assert.equal(output.field.process.message, customerSdk.ProcessSchema);
    assert.partialDeepStrictEqual(roundTrip(output, { process: { ...key, canInput: true } }).process, {
      ...executionKey,
      canInput: true,
    });
  }
});

test("process control never interprets retired wire fields as execution IDs, channels, sizes or outcomes", () => {
  const { spawnProcess, getProcess, killProcess, readOutput, sendInput } =
    customerSdk.ProcessControlService.method;
  const oldString = (number, value) => new BinaryWriter().tag(number, WireType.LengthDelimited).string(value).finish();
  for (const [schema, oldNumber, newNumber] of [
    [customerSdk.ProcessSchema, 1, 15],
    [getProcess.input, 2, 3],
    [killProcess.input, 2, 3],
    [sendInput.input, 2, 4],
    [readOutput.input, 2, 6],
  ]) {
    assert.equal(schema.field.executionId.number, newNumber, schema.typeName);
    assert.equal(schema.fields.some((field) => field.number === oldNumber), false, schema.typeName);
    const decoded = fromBinary(schema, oldString(oldNumber, executionKey.executionId));
    assert.equal(decoded.executionId, "", schema.typeName);
  }
  assert.equal(readOutput.input.field.channel, undefined);
  assert.equal(readOutput.input.fields.some((field) => field.number === 3 || field.number === 7), false);
  assert.equal(readOutput.output.field.byteOffset.number, 4);
  assert.equal(customerSdk.ProcessOutcomeSchema.field.stderrOffset, undefined);
  assert.equal(customerSdk.ProcessOutcomeSchema.fields.some((field) => field.number === 6), false);
  const oldUnknown = new BinaryWriter().tag(2, WireType.Varint).bool(true).finish();
  assert.equal(spawnProcess.output.field.outcome.number, 3);
  assert.equal(spawnProcess.output.fields.some((field) => field.number === 2), false);
  assert.equal(fromBinary(spawnProcess.output, oldUnknown).outcome, customerSdk.OperationOutcome.UNSPECIFIED);
  assert.equal(sendInput.output.field.outcome.number, 2);
  assert.equal(sendInput.output.fields.some((field) => field.number === 1), false);
  assert.equal(fromBinary(sendInput.output, oldString(1, "ok")).outcome, customerSdk.OperationOutcome.UNSPECIFIED);
});

test("process and execution results expose only supported outcomes and termination reasons", () => {
  const values = (schema) => Object.fromEntries(schema.values.map(({ localName, number }) => [localName, number]));
  assert.deepEqual(values(customerSdk.ProcessOutcomeKindSchema), {
    UNSPECIFIED: 0, EXITED: 1, START_FAILED: 2, KILLED: 3, TIMEOUT: 4, DIED: 5, LOST: 6, CANCELED: 7, SIGNALED: 8,
  });
  assert.deepEqual(values(customerSdk.ExecutionTerminationReasonSchema), {
    UNSPECIFIED: 0, KILL: 1, TIMEOUT: 2, CANCELED: 3, START_FAILED: 4,
  });
});

test("GetProcess preserves the distinction between missing and zero result fields", () => {
  const method = customerSdk.ProcessControlService.method.getProcess;
  assert.equal(method.input, customerSdk.GetProcessRequestSchema);
  assert.equal(method.output, customerSdk.GetProcessResponseSchema);
  const { ProcessOutcomeKind, ProcessOutcomeSchema } = customerSdk;
  const pending = create(method.output, { process: {} }).process;
  assert.equal(pending.outcome, undefined);
  const lost = create(ProcessOutcomeSchema, { kind: ProcessOutcomeKind.LOST });
  assert.equal(lost.exitCode, undefined);
  assert.equal(lost.stdoutOffset, undefined);
  const { outcome } = roundTrip(method.output, {
    process: { outcome: { kind: ProcessOutcomeKind.EXITED, exitCode: 0, stdoutOffset: 0n } },
  }).process;
  assert.equal(outcome.kind, ProcessOutcomeKind.EXITED);
  assert.equal(outcome.exitCode, 0);
  assert.equal(outcome.stdoutOffset, 0n);
  assert.equal(outcome.stderrOffset, undefined);
});

test("workspace registration has explicit ownership and independent of live capabilities", () => {
  assert.equal(customerSdk.WorkspaceLifecycle.REGISTERED, 1);
  assert.equal(customerSdk.EnvironmentAvailability.ONLINE, 1);
  assert.equal(customerSdk.WorkspaceOwnerScope.USER, 1);
  assert.equal(customerSdk.WorkspaceOwnerScope.TENANT, 2);
  const { field } = customerSdk.WorkspaceSchema;
  assert.deepEqual(Object.keys(field).sort(), ["createdAt", "environment", "id", "lifecycle", "name", "ownerScope", "ownerUserId"]);
  assert.equal(field.lifecycle.number, 6);
  assert.equal(field.environment.number, 7);
  assert.equal(field.ownerScope.number, 10);
  assert.equal(field.ownerUserId.number, 11);
  assert.equal(field.lifecycle.enum, customerSdk.WorkspaceLifecycleSchema);
  assert.equal(field.ownerScope.enum, customerSdk.WorkspaceOwnerScopeSchema);
  assert.equal(field.environment.message, customerSdk.EnvironmentSchema);
  assert.equal(customerSdk.EnvironmentSchema.field.availability.enum, customerSdk.EnvironmentAvailabilitySchema);
  const { getWorkspace, listWorkspaces, registerMachine, transferWorkspaceScope } = customerSdk.WorkspaceService.method;
  assert.deepEqual(Object.keys(customerSdk.WorkspaceService.method).sort(), [
    "browseDirectory", "deleteWorkspace", "deleteWorkspaceScript", "disableWorkspace", "enableWorkspace", "getWorkspace", "listWorkspaceScripts", "listWorkspaces", "refreshWorkspaceExecutors", "registerMachine", "renameWorkspace", "transferWorkspaceScope", "upsertWorkspaceScript",
  ]);
  assert.deepEqual(Object.keys(registerMachine.input.field), ["name", "ownerScope"]);
  assert.equal(transferWorkspaceScope.input, customerSdk.TransferWorkspaceScopeRequestSchema);
  assert.equal(transferWorkspaceScope.output, customerSdk.TransferWorkspaceScopeResponseSchema);
  assert.equal(getWorkspace.output.field.workspace.message, customerSdk.WorkspaceSchema);
  assert.equal(listWorkspaces.output.field.items.message, customerSdk.WorkspaceSchema);
  const { items } = roundTrip(listWorkspaces.output, {
    items: [
      { lifecycle: customerSdk.WorkspaceLifecycle.REGISTERED },
      { lifecycle: customerSdk.WorkspaceLifecycle.REGISTERED, environment: { files: true, pty: true, ptyViewers: true } },
    ],
  });
  assert.equal(items[0].environment, undefined);
  assert.partialDeepStrictEqual(items[1].environment, { files: true, pty: true, ptyViewers: true });
});

test("process control exposes five unary RPCs, separate from enrollment, credentials and tools", () => {
  assert.equal(customerSdk.WorkspaceService.method.registerMachine.input, customerSdk.RegisterMachineRequestSchema);
  assert.equal(customerSdk.WorkspaceService.method.issueWorkspaceCredential, undefined);
  assert.equal(customerSdk.MachineCredentialService, undefined);
  assert.equal(customerSdk.WorkspacePairingService.method.redeemConnectToken, undefined);
  assert.deepEqual(Object.keys(customerSdk.WorkspacePairingService.method).sort(), [
    "cancelPortalEnrollment",
    "cancelPortalEnrollmentByProof",
    "createConnectToken",
    "createPortalEnrollment",
    "decidePortalEnrollment",
    "getConnectStatus",
    "getPortalEnrollment",
    "getPortalEnrollmentProgress",
    "getWorkspaceEnrollmentReceipt",
    "redeemPortalEnrollment",
    "redeemWorkspaceEnrollment",
  ]);
  assert.equal(
    customerSdk.WorkspacePairingService.method.redeemWorkspaceEnrollment.input,
    customerSdk.RedeemWorkspaceEnrollmentRequestSchema,
  );
  assert.equal(
    customerSdk.WorkspacePairingService.method.redeemWorkspaceEnrollment.output,
    customerSdk.RedeemWorkspaceEnrollmentResponseSchema,
  );
  assert.equal(
    customerSdk.RedeemWorkspaceEnrollmentResponseSchema.field.credentialToken,
    undefined,
  );
  assert.equal(
    customerSdk.WorkspacePairingService.method.getWorkspaceEnrollmentReceipt.input,
    customerSdk.GetWorkspaceEnrollmentReceiptRequestSchema,
  );
  assert.equal(
    customerSdk.WorkspacePairingService.method.getWorkspaceEnrollmentReceipt.output,
    customerSdk.GetWorkspaceEnrollmentReceiptResponseSchema,
  );
  assert.deepEqual(Object.keys(customerSdk.WorkspaceNativeBindingService.method).sort(), [
    "bindWorkspaceNativeSession",
    "getWorkspaceNativeBinding",
    "revokeWorkspaceNativeBinding",
  ]);
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.bindWorkspaceNativeSession.input,
    customerSdk.BindWorkspaceNativeSessionRequestSchema,
  );
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.bindWorkspaceNativeSession.output,
    customerSdk.BindWorkspaceNativeSessionResponseSchema,
  );
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.getWorkspaceNativeBinding.input,
    customerSdk.GetWorkspaceNativeBindingRequestSchema,
  );
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.getWorkspaceNativeBinding.output,
    customerSdk.GetWorkspaceNativeBindingResponseSchema,
  );
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.revokeWorkspaceNativeBinding.input,
    customerSdk.RevokeWorkspaceNativeBindingRequestSchema,
  );
  assert.equal(
    customerSdk.WorkspaceNativeBindingService.method.revokeWorkspaceNativeBinding.output,
    customerSdk.RevokeWorkspaceNativeBindingResponseSchema,
  );
  const processMethods = customerSdk.ProcessControlService.method;
  assert.deepEqual(Object.keys(processMethods).sort(), [
    "getProcess", "killProcess", "readOutput", "sendInput", "spawnProcess",
  ]);
  for (const method of Object.values(processMethods)) {
    assert.equal(method.methodKind, "unary");
    const readOnly = method === processMethods.getProcess || method === processMethods.readOutput;
    assert.equal(
      method.idempotency,
      readOnly ? MethodOptions_IdempotencyLevel.NO_SIDE_EFFECTS : MethodOptions_IdempotencyLevel.IDEMPOTENCY_UNKNOWN,
      method.name,
    );
  }
});

test("process operations distinguish outcomes and expose explicit output slice offsets", () => {
  const { OperationOutcome, OperationOutcomeSchema } = customerSdk;
  const { spawnProcess, sendInput, readOutput } = customerSdk.ProcessControlService.method;
  assert.deepEqual(
    [OperationOutcome.UNSPECIFIED, OperationOutcome.OK, OperationOutcome.FAILED, OperationOutcome.UNKNOWN],
    [0, 1, 2, 3],
  );
  assert.equal(spawnProcess.output.field.startUncertain, undefined);
  assert.equal(spawnProcess.output.field.outcomeUnknown, undefined);
  for (const { output } of [spawnProcess, sendInput]) {
    assert.equal(output.field.outcome.enum, OperationOutcomeSchema);
    for (const outcome of [OperationOutcome.OK, OperationOutcome.FAILED, OperationOutcome.UNKNOWN]) {
      assert.equal(roundTrip(output, { outcome }).outcome, outcome, output.typeName);
    }
  }
  const bytes = Uint8Array.of(0, 27, 255);
  const slice = roundTrip(readOutput.output, {
    data: bytes,
    byteOffset: 100n,
    nextByteOffset: 103n,
    eof: true,
  });
  assert.deepEqual(slice.data, bytes);
  assert.equal(slice.byteOffset, 100n);
  assert.equal(slice.nextByteOffset, 103n);
  assert.equal(slice.eof, true);
});

test("ToolService exposes a single unary Run RPC with expected wire fields", () => {
  assert.deepEqual(Object.keys(customerSdk.ToolService.method), ["run"]);
  const { run } = customerSdk.ToolService.method;
  assert.equal(run.methodKind, "unary");
  assert.equal(run.idempotency, MethodOptions_IdempotencyLevel.IDEMPOTENCY_UNKNOWN);
  assert.equal(run.input, customerSdk.RunRequestSchema);
  assert.equal(run.output, customerSdk.RunResponseSchema);
  assert.equal(run.input.field.executionId.number, 1);
  assert.equal(run.input.field.args.number, 2);
  assert.equal(run.input.field.stdin.number, 3);
  assert.equal(run.input.field.workspaceId.number, 4);
  assert.equal(run.input.field.tenantId.number, 5);
  assert.equal(run.output.field.stdout.number, 1);
  assert.equal(run.output.field.stderr.number, 2);
  assert.equal(run.output.field.exitCode.number, 3);

  const req = roundTrip(run.input, {
    ...executionKey,
    tenantId: "tnt_01h455vb4pex5vsknk084sn02r",
    args: ["help", "list"],
    stdin: Uint8Array.of(10),
  });
  assert.partialDeepStrictEqual(req, {
    ...executionKey,
    tenantId: "tnt_01h455vb4pex5vsknk084sn02r",
    args: ["help", "list"],
  });
  assert.deepEqual(req.stdin, Uint8Array.of(10));

  const resp = roundTrip(run.output, {
    stdout: Uint8Array.of(104, 105),
    stderr: Uint8Array.of(),
    exitCode: 0,
  });
  assert.deepEqual(resp.stdout, Uint8Array.of(104, 105));
  assert.deepEqual(resp.stderr, Uint8Array.of());
  assert.equal(resp.exitCode, 0);
});

test("./internal subpath exposes AuthzService and EventIngressService without customer/admin services", () => {
  assert.ok(internalSdk.AuthzService?.method?.resolveAccess);
  assert.ok(internalSdk.AuthzService?.method?.getTenantLifecycleState);
  assert.ok(internalSdk.AuthzService?.method?.getUserLifecycleState);
  assert.equal(internalSdk.AuthzService.typeName, "memoh.iam.authz.v1.AuthzService");
  assert.ok(internalSdk.ResolveAccessRequestSchema);
  assert.ok(internalSdk.ResolveAccessResponseSchema);
  assert.ok(internalSdk.GetTenantLifecycleStateRequestSchema);
  assert.ok(internalSdk.GetTenantLifecycleStateResponseSchema);
  assert.ok(internalSdk.GetUserLifecycleStateRequestSchema);
  assert.ok(internalSdk.GetUserLifecycleStateResponseSchema);

  assert.ok(internalSdk.EventIngressService?.method?.deliver);
  assert.equal(internalSdk.EventIngressService.typeName, "memoh.events.ingress.v1.EventIngressService");
  assert.ok(internalSdk.DeliverRequestSchema);
  assert.ok(internalSdk.DeliverResponseSchema);
  assert.ok(internalSdk.EventScope);
  assert.ok(internalSdk.EventScopeSchema);
  assert.equal(internalSdk.EventScope.UNSPECIFIED, 0);
  assert.equal(internalSdk.EventScope.TENANT, 1);
  assert.equal(internalSdk.EventScope.GLOBAL, 2);

  for (const forbidden of [
    "AgentPushService",
    "AgentStreamService",
    "WorkspaceOperationsService",
    ...workspaceOperationSchemas,
    "ReadOutputRequestSchema",
    "ReadOutputResponseSchema",
    "ExecutionService",
    "ExecutionSchema",
    "MachineCredentialService",
    "WorkspaceService",
    "ProcessControlService",
    "ProcessService",
    "ToolService",
    "OutputChannel",
    "OutputChannelSchema",
    "PipeModeSchema",
    "TerminalSizeSchema",
    "CloseStdinRequestSchema",
    "CloseStdinResponseSchema",
    "PtyViewerService",
    "TerminalOpenSchema",
    "TerminalReadySchema",
    "ConnectTerminalRequestSchema",
    "ConnectTerminalResponseSchema",
    "SiteService",
    "AuthService",
    "NativeSessionService",
    "AccountService",
    "TenantService",
    "CredentialService",
    "WorkspaceNativeBindingService",
    "StaffService",
    "NotificationService",
    "AdminIAMService",
    "AdminAccountService",
    "AdminAuthService",
    "AdminStaffService",
    "AdminTenantService",
    "AdminNotificationService",
    "LinkService",
    "CliRequestSchema",
    "CliResponseSchema",
    "InternalIAMService",
    "InternalCredentialService",
  ]) {
    assert.equal(forbidden in internalSdk, false, `./internal must not expose ${forbidden}`);
  }
  const exportedServices = Object.keys(internalSdk).filter((k) => /Service$/.test(k)).sort();
  assert.deepEqual(exportedServices, ["AuthzService", "EventIngressService"]);
});

test("100% export coverage across all generated memoh/* proto files by plane", () => {
  const indexSrc = readFileSync(join(pkgRoot, "src", "index.ts"), "utf8");
  const internalSrc = readFileSync(join(pkgRoot, "src", "internal.ts"), "utf8");

  const pbFiles = walkGeneratedPbFiles(genMemohDir);
  assert.ok(pbFiles.length > 0, "expected generated memoh/*_pb.ts files");

  for (const filePath of pbFiles) {
    const rel = relative(genMemohDir, filePath).replaceAll("\\", "/");
    if (rel === "common/v1/options_pb.ts") {
      continue;
    }
    assert.equal(rel.includes("/admin/"), false, `OSS SDK must not generate admin protos: ${rel}`);

    const { runtime, types } = parseGeneratedExports(filePath);
    let targetBarrel;
    let targetSrc;
    let planeLabel;

    if (rel.includes("/authz/v1/") || rel.startsWith("events/ingress/v1/")) {
      targetBarrel = internalSdk;
      targetSrc = internalSrc;
      planeLabel = "./internal";
    } else {
      targetBarrel = customerSdk;
      targetSrc = indexSrc;
      planeLabel = ".";
    }

    for (const sym of runtime) {
      assert.ok(
        sym in targetBarrel,
        `${planeLabel} missing runtime export ${sym} from memoh/${rel}`,
      );
    }
    for (const sym of types) {
      const alias = rel === "common/v1/errors_pb.ts" && sym === "FieldViolation"
        ? "type FieldViolation as ProtoFieldViolation"
        : `type ${sym}`;
      assert.ok(
        targetSrc.includes(alias),
        `${planeLabel} missing type export '${alias}' from memoh/${rel}`,
      );
    }
  }
});

test("OSS error-tracking sources contain zero hardcoded Telegram bot path regexes", () => {
  for (const rel of [
    "error-tracking.ts",
    "error-tracking-core.ts",
    "error-tracking-replay.ts",
    "build-options.js",
  ]) {
    const src = readFileSync(join(pkgRoot, "src", rel), "utf8");
    assert.equal(src.includes("BOT_PATH_PATTERN"), false, `${rel} must not contain BOT_PATH_PATTERN`);
    assert.equal(/\/bot\[/.test(src), false, `${rel} must not contain /bot[ regex`);
    assert.equal(/telegram/i.test(src), false, `${rel} must not reference telegram`);
  }
});

test("OSS error-tracking-core and root index never import @sentry/* or eagerly re-export runtime/replay/internal shims", () => {
  const coreSrc = readFileSync(join(pkgRoot, "src", "error-tracking-core.ts"), "utf8");
  const runtimeSrc = readFileSync(join(pkgRoot, "src", "error-tracking.ts"), "utf8");
  const indexSrc = readFileSync(join(pkgRoot, "src", "index.ts"), "utf8");

  assert.equal(coreSrc.includes("@sentry/"), false, "error-tracking-core.ts must not reference @sentry/*");
  assert.equal(
    indexSrc.includes("./error-tracking.js"),
    false,
    "index.ts must not eagerly re-export ./error-tracking.js",
  );

  for (const [label, src] of [
    ["error-tracking-core.ts", coreSrc],
    ["error-tracking.ts", runtimeSrc],
    ["index.ts", indexSrc],
  ]) {
    assert.equal(src.includes("@sentry/replay"), false, `${label} must not import @sentry/replay`);
    assert.equal(src.includes("replayIntegration"), false, `${label} must not reference replayIntegration`);
    assert.equal(src.includes("getReplay"), false, `${label} must not reference getReplay`);
  }
  assert.equal(
    indexSrc.includes("error-tracking-replay"),
    false,
    "index.ts must not eagerly export error-tracking-replay",
  );
  assert.equal(typeof customerSdk.createMemohSentryBundleDefines, "function");
  assert.equal(Array.isArray(customerSdk.SAFE_UI_QUERY_KEYS), true);
  assert.equal(Object.isFrozen(customerSdk.SAFE_UI_QUERY_KEYS), true);
  assert.equal(customerSdk.SAFE_UI_QUERY_KEYS.length, 25);
  assert.equal("createErrorTracker" in customerSdk, false);
  assert.equal("initErrorTracker" in customerSdk, false);
  assert.equal("initErrorTrackerFromSiteMeta" in customerSdk, false);
  assert.equal("registerClientPathRedactors" in customerSdk, false);
  assert.equal("getClientPathRedactors" in customerSdk, false);
  assert.equal("registerClientPathRedactors" in errorTrackingSdk, false);
  assert.equal("getClientPathRedactors" in errorTrackingSdk, false);
  assert.equal(typeof errorTrackingSdk.createErrorTracker, "function");
  assert.equal(typeof errorTrackingSdk.initErrorTracker, "function");
  assert.equal("createReplayIntegration" in customerSdk, false);
  assert.equal("attachReplayIntegration" in customerSdk, false);
  assert.equal("MEMOH_REPLAY_PRIVACY_DEFAULTS" in customerSdk, false);
  assert.equal("MEMOH_REPLAY_BLOCK_SELECTORS" in customerSdk, false);
  assert.equal("MEMOH_REPLAY_UNMASK_SELECTORS" in customerSdk, false);
  assert.equal("MEMOH_REPLAY_UNBLOCK_SELECTORS" in customerSdk, false);
});

test("package.json declares ., ./internal, ./build-options, ./error-tracking, and ./error-tracking-replay without ./admin", () => {
  const pkg = JSON.parse(readFileSync(join(pkgRoot, "package.json"), "utf8"));
  assert.equal(pkg.exports["."], "./src/index.ts");
  assert.equal("./admin" in pkg.exports, false);
  assert.equal(pkg.exports["./internal"], "./src/internal.ts");
  assert.deepEqual(pkg.exports["./build-options"], {
    types: "./src/build-options.d.ts",
    default: "./src/build-options.js",
  });
  assert.equal(pkg.exports["./error-tracking"], "./src/error-tracking.ts");
  assert.equal(pkg.exports["./error-tracking-replay"], "./src/error-tracking-replay.ts");
});
