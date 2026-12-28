import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import * as customerSdk from "../node_modules/.cache/api-sdk-test/index.js";
import * as internalSdk from "../node_modules/.cache/api-sdk-test/internal.js";
import * as errorTrackingSdk from "../node_modules/.cache/api-sdk-test/error-tracking.js";

const pkgRoot = join(dirname(fileURLToPath(import.meta.url)), "..");
const genMemohDir = join(pkgRoot, "src", "gen", "memoh");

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

test("chat admits inputs once and watches command results separately", () => {
  const { submitControl, watchTurn } = customerSdk.AgentChatService.method;
  assert.equal(submitControl.methodKind, "unary");
  assert.equal(watchTurn.methodKind, "server_streaming");
  assert.equal("runTurn" in customerSdk.AgentChatService.method, false);
  const ids = { conversationId: "conversation", messageId: "message" };
  const input = create(customerSdk.ChatInputSchema, { text: "next" });
  const command = create(submitControl.input, { ...ids, action: { case: "input", value: input } });
  const decoded = fromBinary(submitControl.input, toBinary(submitControl.input, command));
  assert.deepEqual(decoded.action, { case: "input", value: input });
  const receipt = create(submitControl.output, ids);
  assert.equal(receipt.conversationId, ids.conversationId);
  assert.equal(receipt.messageId, ids.messageId);
  for (const event of [
    { case: "controlApplied", value: create(customerSdk.ControlAppliedSchema) },
    { case: "completedTurnClock", value: 9007199254740993n },
  ]) {
    const wire = toBinary(watchTurn.output, create(watchTurn.output, { event }));
    assert.deepEqual(fromBinary(watchTurn.output, wire).event, event);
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
  const { getConversationState, observe } = customerSdk.AgentObservationService.method;
  const { getConversation } = customerSdk.AgentChatService.method;
  for (const { output } of [getConversation, getConversationState, observe]) {
    const wire = toBinary(output, create(output, { state }));
    assert.deepEqual(fromBinary(output, wire).state, state);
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
  });
  assert.equal(mfaStatus.hasPassword, true);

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
    "AdminIAMService",
    "AdminAccountService",
    "AdminAuthService",
    "AdminStaffService",
    "AdminTenantService",
    "AdminNotificationService",
    "AdminNotificationsService",
    "LinkService",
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
  ]) {
    assert.equal(forbidden in customerSdk, false, `customer barrel must not expose ${forbidden}`);
  }

  const exportedServices = exportedKeys.filter((k) => /Service$/.test(k)).sort();
  assert.deepEqual(exportedServices, [
    "AccountService",
    "AgentChatService",
    "AgentObservationService",
    "AuthService",
    "CredentialService",
    "LlmProviderService",
    "NotificationService",
    "ProcessService",
    "SiteService",
    "TenantService",
    "WorkspaceService",
  ]);
  assert.deepEqual(
    exportedServices.map((k) => customerSdk[k].typeName),
    [
      "memoh.iam.v1.AccountService",
      "memoh.agentsession.v1.AgentChatService",
      "memoh.agentsession.v1.AgentObservationService",
      "memoh.iam.v1.AuthService",
      "memoh.iam.v1.CredentialService",
      "memoh.llmrequests.v1.LlmProviderService",
      "memoh.notifications.v1.NotificationService",
      "memoh.workspace.v1.ProcessService",
      "memoh.site.v1.SiteService",
      "memoh.iam.v1.TenantService",
      "memoh.workspace.v1.WorkspaceService",
    ],
  );

  // Strict message/schema plane isolation: zero .admin., .authz., or .ingress. descriptors in customer barrel.
  const leakedSchemas = exportedKeys
    .filter((k) => /Schema$/.test(k))
    .filter((k) => /\.(admin|authz|ingress)\./.test(customerSdk[k]?.typeName ?? ""));
  assert.deepEqual(leakedSchemas, []);

  assert.equal(existsSync(join(genMemohDir, "workspace", "link")), false);
  assert.equal(existsSync(join(genMemohDir, "workspace", "forwarding")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "template")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "template")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "iam", "admin")), false);
  assert.equal(existsSync(join(pkgRoot, "src", "gen", "memoh", "notifications", "admin")), false);
});

test("GetProcess preserves the distinction between missing and zero result fields", () => {
  const method = customerSdk.ProcessService.method.getProcess;
  assert.equal(method.input, customerSdk.GetProcessRequestSchema);
  assert.equal(method.output, customerSdk.GetProcessResponseSchema);
  const pending = create(method.output, { process: {} }).process;
  assert.equal(pending.result, undefined);
  assert.equal(pending.exitCode, undefined);
  assert.equal(pending.stdoutOffset, undefined);
  const exited = create(method.output, {
    process: { result: customerSdk.ProcessResult.EXIT, exitCode: 0, stdoutOffset: 0n },
  }).process;
  assert.equal(exited.result, customerSdk.ProcessResult.EXIT);
  assert.equal(exited.exitCode, 0);
  assert.equal(exited.stdoutOffset, 0n);

  // Verify strong workspace enums are exported on the customer barrel.
  assert.equal(customerSdk.WorkspaceKind.USER_MACHINE, 1);
  assert.equal(customerSdk.WorkspaceOwnership.PERSONAL, 1);
  assert.equal(customerSdk.WorkspaceOwnership.TENANT, 2);
  assert.equal(customerSdk.WorkspaceLifecycle.REGISTERED, 1);
  assert.equal(customerSdk.EnvironmentAvailability.ONLINE, 1);
  assert.equal(customerSdk.WorkspaceAccessLevel.WRITE_EXECUTE, 4);
  assert.equal(customerSdk.InputOutcome.OK, 1);
  assert.equal(customerSdk.OutputChannel.STDOUT, 1);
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
    "ProcessService",
    "SiteService",
    "AuthService",
    "AccountService",
    "TenantService",
    "CredentialService",
    "StaffService",
    "NotificationService",
    "AdminIAMService",
    "AdminAccountService",
    "AdminAuthService",
    "AdminStaffService",
    "AdminTenantService",
    "AdminNotificationService",
    "LinkService",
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
