Memoh mobile SDK

Use one root client per server and account slot. Keep it alive while chat pages
are open. The host owns UI, signing, permissions and credentials. Physical
devices, secure storage and external sign-in remain unverified.

1. Install

iOS 16+, Swift 6, arm64 devices and Apple Silicon simulators
Add the extracted directory as a local Swift package and import MemohSDK.
For manual linking use ios/MemohCore.xcframework (MemohCore C ABI) and compile
MemohClient.swift, MemohCommands.swift and MemohKeychain.swift from ios/.

Android API 26+, Kotlin 2.2+, JVM 17
Copy android/memoh-client.aar to the app module's libs/. It includes JNI and
consumer rules. Use Android's org.json. Restrict every variant to these ABIs,
including apps with 32-bit dependencies. In build.gradle.kts use

android {
    defaultConfig {
        ndk { abiFilters.addAll(listOf("arm64-v8a", "x86_64")) }
    }
}
dependencies {
    implementation(files("libs/memoh-client.aar"))
    implementation(kotlin("stdlib"))
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-core:1.9.0")
}

Use coroutines for suspend calls and close sessions on disposal. On both
platforms render on the UI thread and keep storage and networking off it.

2. Connect

Choose the contract before login. Unknown fields can fail. Never probe by
replaying writes. Each contract/*.bin is a protobuf FileDescriptorSet. Its JSON
index maps commands to RPCs and payload types. tenant marks scoped requests
and aggregate indicates automatic pagination.

- contract/baseline.bin uses separate chat and observation services by default.
- contract/stream.bin uses AgentStreamService. On a fresh root dispatch
  {"op":"protocol","streamService":true} once. The choice survives logout.

Generate a stable UUID per account slot. Omit the store for memory-only use.
Set language for Accept-Language and solveCaptcha for challenges. Roots and
pages start at scope 0. Capture each returned scope and ignore stale updates.

Offer only methods from site.capabilities?.authMethods (Swift) or site.authMethods
(Kotlin). The last line of each example assumes the user chose email_otp on
the baseline contract.

Swift (URLSession actor)
let client = try MemohClient(origin: url, credentials: MemohKeychain(slot: slot))
let site = try await client.execute(.site(scope: 0))
let otp = try await client.execute(.sendCode(scope: 0, email: email))

Kotlin (import org.memoh.client.*)
val client = MemohSession(url, MemohKeyStore(context, slot))
val site = client.execute(MemohCommand.site(0))
val otp = client.execute(MemohCommand.sendCode(0, email = email))

Use execute for typed unary calls. MemohCommand takes scope and native inputs
including byte arrays. Read raw for extra fields. Use perform for custom
commands and streaming callbacks.

- Swift throws MemohClient.Failure.rejected with Data. Omitted defaults may be nil.
- Kotlin throws MemohRejection for typed calls. Check error on raw replies.
- project evaluates rule and input locally, including teamSlug and profileSteps.

Use a trusted HTTPS origin without credentials, path, query or fragment.
Test HTTP on localhost, 127.0.0.1 or ::1 with DEBUG in Swift or
allowEmulatorHost=true in Kotlin. Android also accepts 10.0.2.2 in this mode.
Set the app's cleartext policy separately.

The original contract is immutable. Its seven historical source files and
the shared protobuf descriptors in baseline/shared.protoset are sufficient
for offline builds. The latter contains the five original dependencies marked
shared in baseline.lock, exported together with protoc --include_source_info
in manifest order. The first line pins the complete original descriptor.
Use sh verify-baseline.sh in the repository to verify both contracts. Change
only the live schemas when extending the current service.

Use a separate root with bearerToken and bearerTokenId (the grant's pat.id)
for device grants. Its pages share revocation and never persist cookies.
Always pass the ID when managing other tokens. A legacy client without an ID
assumes that a successful revocation applies to its own grant.
Revoke a temporary grant through its own client even if session restoration
failed. A new root can submit revokePersonalToken with scope 0.
Use passive=true for automatic list refreshes only, including pinned details.

The command boundary is UTF-8 JSON. Preserve decimal clock strings and opaque
offsets. Never log command bodies, cookies, pending inputs or transport plans.

3. Authenticate

For returning users call restoreSession at the root scope. The adapters load cookies at creation.
For raw {"op":"restoreSession"} load cookies first. The optional hint comes
from {"op":"sessionHint","scope":6} and carries version, userId and tenantId. Rust validates the account and all
membership pages before publishing state. The hint grants no access.

Send email, otp.challengeId and code to verifyCode. Only kind=authenticated
starts a session. For mfa use mfaTicket with verifyMfa or passkey. For signup
show pendingSignup and submit only accepted document versions. Upon
iam.legal_acceptance_required reload pendingSignup for a ticket or site for
password registration. Require fresh consent. The deployment handles waitlists.

Handle trust checks, cancellation and platform prompts in the app.

- CAPTCHA. On captcha_required return a fresh proof from challenge.providers
  for challenge.action. Add captcha with provider, action, token and scope to
  the original command. Never load scripts from arbitrary challenge origins.
- Passkeys. Configure Apple association or Android asset links and allowed
  origins. For login, MFA, registration or step-up, passkey supplies options
  and expects the platform response.
- OAuth. Resolve oauthStart against the trusted origin. Browser login and
  beginOAuthLink need server support for native session exchange. Cookies
  stay in the browser. The SDK has no OAuth callback or WebView import.

Only missing proofs or unavailable providers allow a fresh challenge. Never
automatically replay rejected proofs, bad credentials, invalid MFA codes or
ambiguous writes. A failed login alone does not revoke an existing session.

On iam.step_up_required, execute calls verify. Use one offered proof. Password
and TOTP omit the challenge ID. Passkeys use their own ceremony. For selected
email_otp the callback may repeat once the ID arrives.

Email state       Swift          Kotlin
No ID             .requestEmail  MemohStepUp.RequestEmail
ID available      .otp(code)     MemohStepUp.Otp(code)

Success permits one retry. Without verify, use beginStepUp and verifyStepUp
or the passkey pair, then retry explicitly only in the original view.

4. Select a workspace

Use ProtoJSON fields on the authenticated root. A cold me checks credentials
and memberships. Later me calls refresh the profile. Login and restore return
tenants. Refresh with tenants. For the picker read items and workspaceCount
from raw. Only the first workspaceCount entries allow chat. An empty
activeTenantId still allows account access. Suspended tenants retain support
access. Owners can select an unsuspended tenant pending deletion and call
restoreTenant with the returned scope.

Task             Commands
Profile          me, profile with changed fields
Sessions         devices, revokeDevice with sessionId
Permissions      grantableScopes
Tenant keys      tenantKeys, createTenantKey, rotateTenantKey, revokeTenantKey
Personal tokens  personalTokens, createPersonalToken, rotatePersonalToken, revokePersonalToken
Models           getProvider, modelCatalog, createProvider, updateProvider, deleteProvider,
                 probeProvider, refreshCatalog, probeAcpProvider (stream only)

After loading tenants, call selectTenant with tenantId. Use the returned scope
as authScope even for the same tenant. Fork one page per chat or list for
independent request IDs. Pass managementTenant for another verified tenant
without changing the foreground chat.

Swift
let identity = try await client.identity(scope: authScope)
let page = try await client.fork(identity)
let opened = try await page.open(scope: 0, conversationId: UUID(), fresh: true)
let list = try await client.fork(identity, managementTenant: identity.tenantId)

Kotlin
val identity = client.identity(authScope)
val page = client.fork(identity)
val opened = page.open(0, java.util.UUID.randomUUID().toString(), fresh = true)
val list = client.fork(identity, managementTenant = identity.tenantId)

agents returns one default assistant without create or delete. providers
returns models. sessions calls ListConversations. For a retained list, use
directory with pinnedIds and stable pageSize and includeArchived. Poll visible
lists at pollMs with more=false, page with more=true. Rust stops on repeated
cursors. Remove only removedPins and retry failedIds on a later refresh.

Run project with modelPicker and pass models, query and optional preferred
(providerId, model, reasoningEffort). Search filters value.models only.
Validate value.selection against the full list. Persist choices per origin,
user and tenant. Keep token limits as decimal strings.

For sessionSections supply items, pinnedIds and groups of {id, sessionIds}.
Pins come first. The first matching group owns each remaining session.
Sort by updated_at, manual or last_prompted (lastPromptedAt in milliseconds).

On the stream contract, registerPushDevice takes a random UUID bindingId,
provider and token on the selected account. Renew with the same ID.
Call unregisterPushDevice with the ID before switching accounts or tenants,
revoking permission or signing out. Never log tokens or change credentials.

5. Send and receive

Read externalEvent from history rows. Display source, eventId, text and
attachments, including file-only events. Use row keys for identity. End
the preceding assistant reply and exclude the event from copy and retry.

Use a fresh conversation UUID for new. On first send pass providerId and model
from providers.models (providerId and slug). For existing history, replace the
example IDs and scopes below. Give every submission a fresh messageId UUID.

{"op":"tenants","scope":6}
{"op":"selectTenant","scope":6,"tenantId":"00000000-0000-4000-8000-000000000002"}
{"op":"agents","scope":7}
{"op":"providers","scope":7}
{"op":"sessions","scope":7}
{"op":"open","managed":true,"scope":7,"conversationId":"00000000-0000-4000-8000-000000000001"}
{"op":"draft","scope":8,"text":"Hello"}
{"op":"send","scope":8,"messageId":"00000000-0000-4000-8000-000000000006"}

Run one follow(scope, onUpdate) task per visible page, outside callbacks.
Use managed=true on raw open, new or recover for bounded read retries.

- Existing chat. Render open or reopen updates immediately. Start follow
  after success with the returned scope. A listener launched at the first
  snapshot waits for the SDK to release Observe on that page and scope.
- New chat. Send asynchronously. Start follow on admitted=true with scope
  and messageId. History and observation run alongside WatchTurn. Appended
  inputs share the watch. follow reloads and resubscribes in the same scope.
  For one cycle use observe.
- Leave a page by cancelling opening and listening tasks. Discard revoked
  pages immediately, even if cancellation arrives later. Local cancellation
  stops transport. Use stop to interrupt generation on the server.

Action       Swift                                   Kotlin
Live state   try await page.view(scope: scope)        page.view(scope)
Merged rows  try await page.transcript(scope: scope)  page.transcript(scope)
Server stop  try await page.stop(scope: scope)        page.stop(scope)

Read view at display rate. Raw view needs includeText=true for slot text.
Use canSend, canStop and window for control availability and window generation.
state includes settings and usage, live.target previews settings. Check
settlement and recoverable after interruptions.

transcript merges history, pending inputs, reasoning and tools. It returns
the last 100 rows by default. Use start and limit (1–500) locally. Fetch older
history with older when nextBefore exists. Anchor scrolling by key. For full
snapshots, apply changes by key, append text deltas, replace tool values and
place live slots against saved rows using edits.

On an idle loaded chat, compact reduces context. config accepts providerId,
model and optional reasoningEffort or serviceTier. On the same model, omit
serviceTier to keep it or pass "" to clear. Both commands preserve drafts and
send resume=false. Read settings even on an unchanged head.

6. Stream contract

- sessions accepts includeArchived. For sessions, detail, renameSession,
  archiveSession or deleteSession, use requestTenant for background access
  under the authenticated scope. Rust checks membership. Pass conversationId
  and title for renaming or archived for archiving. Confirm deletion first.
  Refresh on invalidateDirectory. On removeCheckpoint close only that view
  and erase only checkpointKey, the JSON string [userId, tenantId, conversationId].
- On the current tenant, fork takes a fresh targetConversationId, revert takes
  targetCommitIndex. Both bind the revision. Send expectedRevertClock for
  delayed actions. cancelInput takes a pending messageId.
- Use continueTurn with a new messageId when allowed. Neither resumed generation
  nor ownerless system turns accept appends. Wait for system turns to settle.
- Running turns accept config. Parked turns allow stop, answer or text and
  attachments without model changes. Clock-targeted stops reread state.
- Read pendingAsks from view or snapshot. Send answer with a fresh messageId,
  askId, expectedRevertClock and answers keyed by question ID.
- First input and config accept workspaceId and optional workingDirectory.
  To detach use clearWorkspace on config without a workspace ID.
- Handle file selection and rendering in the host. Use uploadAttachment and
  attachment. Pass references in send's attachments array. Text is optional.

7. Storage and failure handling

Keep credentials outside Rust. Keep raw secrets and requests out of views.
There is no SQLite store.
Never persist challenges, one-time secrets or plaintext secret answers.

Store                  Contract
MemohKeychain          HTTPS, device-only Keychain while unlocked
MemohKeyStore          HTTPS, Android Keystore per record, atomic no-backup files
MemohCredentialStore   Custom cookie store per account slot and origin
MemohRecoveryStore     Credential store with checkpoints

Replace the cookie set on save. Erase empty sets. On HTTPS persist only unexpired,
secure, persistent HttpOnly __Host-memoh_sid cookies for the exact host and root
path. Challenge cookies stay in memory. Protect drafts and pending inputs like credentials.

- With a recovery store, send saves the pending ID and text before dispatch.
  On MemohClient.Failure.checkpointFailed or MemohCheckpointFailure the
  request has not started. Keep attachments for manual retry. Track unsent
  conversation IDs per origin, user and tenant to reopen local drafts.
- After edits, admission and settlement call saveCheckpoint(scope:) in Swift
  or saveCheckpoint(scope) in Kotlin. This saves the editor and a separate
  hint. A forced exit can lose unsaved changes.
- After restoreSession verify the original user and tenant, fork a page and
  call reopen with its scope and conversationId. It reads the server when no
  checkpoint exists. Raw recover accepts the checkpoint field for the same
  identity, tenant and chat. Recovery never resubmits.
- For uncertain delivery, resume reconciles the original ID. After a terminal
  receipt it retries history only. Reconcile before manual draft recovery.
  Only the user may send again. File-only checkpoints retain just the ID.
  On attachmentRequired from restoreInput ask the user to reselect the file.
- Pending settings retain the ID to watch. On confirmSettings show current
  settings before issuing confirmSettings.
- renew_session means the deduplication budget ran out. Save a checkpoint,
  recreate the root with the same store and restore the session.
- On chat 403 or 404 clear the transcript and show the access state.
- On signed_out or account_changed discard credentials and views. Expiry
  clears cookies and hints. Log in on a fresh root. Unlock drafts only for
  the same user, tenant and chat.
- If saving a new session cookie fails, subsequent requests keep the previous
  cookie, if any. When the core reports expiry it revokes all pages and drops
  the in-memory credentials even if the store is unavailable.
- Failed storage writes during response handling, logout or invalidate surface
  as MemohClient.Failure.storageUnavailable in Swift and
  IllegalStateException("storage_unavailable") in Kotlin. A server write may
  already have succeeded. Retry cleanup without repeating the operation.
- Logout revokes pages and erases the slot. deleteAccount does the same only
  after confirmation (accountDeleted). Use the returned anonymous scope for
  login. Report and retry failed logout or storage cleanup before reuse.

8. Direct Rust and C integration

Use Client::new(), dispatch(command) and feed(request_id, status, bytes, end)
with UTF-8 JSON. Serialize calls and destruction per handle. memoh_client_fork
takes scope, userId, tenantId and management. NULL means rejection. Free results
with memoh_result_free and handles with memoh_client_free.

1. Publish snapshot and changes before executing request. Honor delayMs on
   every request, including reconnects. POST to the relative path at the trusted
   origin with supplied headers and cookies. Decode bodyBase64 once.
2. Feed chunks under the original ID until another plan or ended supersedes
   the request. Use end=true for EOF and status=0 for transport loss. Never
   send an extra EOF for a superseded request.
3. On cancellation dispatch cancel with numeric id and started. Use started=false
   only if the request definitely never left the client. Ignore stale_request
   and stale_scope.

For records (timestamps and thought counts) pass first and last as decimal
strings. For work pass positions with string commitIndex and numeric partIndex.
Set segmented=true for segmented reads and return nextBefore as before without
changing the interval. Use decimal revision strings and discard stale ranges.

Examples

examples/Smoke.swift and examples/Smoke.kt use local fixtures on 127.0.0.1.
Keep fixture answers, markers, hints and stores separate from real accounts.

--authfaults   Typed login, MFA, step-up, directory and expiry
--race         Concurrent pages, send and follow
--handoff      Observation during open
--reopen       Observation during recovery
