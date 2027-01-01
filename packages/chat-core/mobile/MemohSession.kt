package org.memoh.client

import java.io.Closeable
import java.io.IOException
import java.util.Base64
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Job
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.supervisorScope
import kotlinx.coroutines.async
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.suspendCancellableCoroutine
import okhttp3.Call
import okhttp3.Callback
import okhttp3.Dispatcher
import okhttp3.Cookie
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import org.json.JSONObject

/** Scope storage to the exact server origin and account container. Replace the previous set on save. */
interface MemohCredentialStore {
    fun load(origin: HttpUrl): List<Cookie>
    fun save(origin: HttpUrl, cookies: List<Cookie>)
}

/** Explicit logout and confirmed account deletion erase the entire recovery slot. */
interface MemohRecoveryStore : MemohCredentialStore {
    fun read(origin: HttpUrl, key: String): ByteArray?
    fun write(origin: HttpUrl, key: String, value: ByteArray?)
    fun erase(origin: HttpUrl)
}

/** The pending input could not be persisted. Its submit request never started. */
class MemohCheckpointFailure internal constructor(cause: Exception) : Exception("checkpoint_failed", cause)

data class MemohCaptchaProvider(val provider: String, val siteKey: String, val scriptOrigin: String?)
data class MemohCaptchaChallenge(val action: String, val providers: List<MemohCaptchaProvider>)
class MemohCaptchaProof(val provider: String, val token: String)
typealias MemohCaptchaSolver = suspend (MemohCaptchaChallenge) -> MemohCaptchaProof

data class MemohIdentity(val scope: Long, val userId: String, val tenantId: String)
data class MemohSlot(val key: String, val text: String?, val tool: JSONObject?, val commit: String?)
data class MemohEdit(val source: String, val index: Int, val replace: Int?)
private fun <T> JSONObject.objects(key: String, decode: (JSONObject) -> T): List<T> =
    optJSONArray(key)?.let { values -> List(values.length()) { decode(values.getJSONObject(it)) } }.orEmpty()

/** Decode ProtoJSON defaults once. Never pass a 64-bit index or token count through Double. */
class MemohPosition internal constructor(v: JSONObject) {
    val commitIndex = v.stringOrNull("commitIndex")
    val partIndex = v.optInt("partIndex")
}

class MemohSettings internal constructor(v: JSONObject) {
    val providerId = v.stringOrNull("providerId")
    val protocol = v.stringOrNull("protocol")
    val model = v.stringOrNull("model")
    val reasoningEffort = v.stringOrNull("reasoningEffort")
    val thinkingBudgetTokens = v.stringOrNull("thinkingBudgetTokens")
    val serviceTier = v.stringOrNull("serviceTier")
    val workspaceId = v.stringOrNull("workspaceId")
    val workingDirectory = v.stringOrNull("workingDirectory")
}

class MemohPendingAsk internal constructor(v: JSONObject) {
    class Question internal constructor(v: JSONObject) {
        class Option internal constructor(v: JSONObject) {
            val label = v.stringOrNull("label")
            val description = v.stringOrNull("description")
        }
        val id = v.stringOrNull("id")
        val header = v.stringOrNull("header")
        val question = v.stringOrNull("question")
        val options = v.objects("options", ::Option)
        val isMultiSelect = v.optBoolean("isMultiSelect")
        val isSecret = v.optBoolean("isSecret")
    }
    val askId = v.stringOrNull("askId")
    val questions = v.objects("questions", ::Question)
}

class MemohState internal constructor(v: JSONObject) {
    class Input internal constructor(v: JSONObject) {
        class Attachment internal constructor(v: JSONObject) {
            val kind = v.stringOrNull("kind")
            val mimeType = v.stringOrNull("mimeType")
            val name = v.stringOrNull("name")
            val url = v.stringOrNull("url")
            val sizeBytes = v.stringOrNull("sizeBytes")
            val storageKey = v.stringOrNull("storageKey")
        }
        val messageId = v.stringOrNull("messageId")
        val text = v.stringOrNull("text")
        val attachments = v.objects("attachments", ::Attachment)
    }
    class Tool internal constructor(v: JSONObject) {
        val instanceId = v.stringOrNull("instanceId")
        val name = v.stringOrNull("name")
        val title = v.stringOrNull("title")
        val isError = v.optBoolean("isError")
    }
    class Usage internal constructor(v: JSONObject) {
        val providerId = v.stringOrNull("providerId")
        val protocol = v.stringOrNull("protocol")
        val model = v.stringOrNull("model")
        val inputTokens = v.stringOrNull("inputTokens")
        val outputTokens = v.stringOrNull("outputTokens")
        val cachedTokens = v.stringOrNull("cachedTokens")
        val cacheCreationTokens = v.stringOrNull("cacheCreationTokens")
        val reasoningTokens = v.stringOrNull("reasoningTokens")
        val totalTokens = v.stringOrNull("totalTokens")
        val contextWindowTokens = v.stringOrNull("contextWindowTokens")
        val durationMs = v.stringOrNull("durationMs")
        val ttftMs = v.stringOrNull("ttftMs")
        val retries = v.optInt("retries")
    }
    val conversationId = v.stringOrNull("conversationId")
    val initialized = v.optBoolean("initialized")
    val revertClock = v.stringOrNull("revertClock")
    val headCommitIndex = v.stringOrNull("headCommitIndex")
    val turnClock = v.stringOrNull("turnClock")
    val turnOpen = v.optBoolean("turnOpen")
    val stage = v.stringOrNull("stage")
    val phase = v.stringOrNull("phase")
    val activeMessageId = v.stringOrNull("activeMessageId")
    val pending = v.objects("pending", ::Input)
    val errorCode = v.stringOrNull("errorCode")
    val outcome = v.stringOrNull("outcome")
    val pendingTools = v.objects("pendingTools", ::Tool)
    val settings = v.optJSONObject("settings")?.let(::MemohSettings)
    val resumeReason = v.stringOrNull("resumeReason")
    val latestUsage = v.optJSONObject("latestUsage")?.let(::Usage)
    val failureNotice = v.stringOrNull("failureNotice")
    val canAppend = v.optBoolean("canAppend")
}

class MemohHistoryItem internal constructor(v: JSONObject) {
    class Tool internal constructor(v: JSONObject) {
        val instanceId = v.stringOrNull("instanceId")
        val name = v.stringOrNull("name")
        val title = v.stringOrNull("title")
        val argumentsJson = v.stringOrNull("argumentsJson")
        val resultJson = v.stringOrNull("resultJson")
        val timeoutAt = v.stringOrNull("timeoutAt")
        val isError = v.optBoolean("isError")
    }
    class Work internal constructor(v: JSONObject) {
        val first = v.optJSONObject("first")?.let(::MemohPosition)
        val last = v.optJSONObject("last")?.let(::MemohPosition)
        val toolCount = v.stringOrNull("toolCount")
        val progressCount = v.stringOrNull("progressCount")
        val reasoningCount = v.stringOrNull("reasoningCount")
    }
    class ExternalEvent internal constructor(v: JSONObject) {
        val source = v.stringOrNull("source")
        val eventId = v.stringOrNull("eventId")
        val text = v.stringOrNull("text")
        val attachments = v.objects("attachments") { MemohState.Input.Attachment(it) }
    }
    val key = v.getString("key")
    val source = v.getString("source")
    val kind = v.getString("kind")
    val pos = v.optJSONObject("pos")?.let(::MemohPosition)
    val text = v.stringOrNull("text")
    val outcome = v.stringOrNull("outcome")
    val event = v.stringOrNull("event")
    val hasNotice = v.optBoolean("hasNotice")
    val user = v.optJSONObject("user")?.let { MemohState.Input(it) }
    val externalEvent = v.optJSONObject("externalEvent")?.let(::ExternalEvent)
    val tool = v.optJSONObject("tool")?.let(::Tool)
    val work = v.optJSONObject("work")?.let(::Work)
}

class MemohTranscript internal constructor(v: JSONObject) {
    val scope = v.getLong("scope")
    val window = v.getLong("window")
    val start = v.getInt("start")
    val total = v.getInt("total")
    val items = v.objects("items", ::MemohHistoryItem)
}

class MemohRejection internal constructor(val detail: JSONObject) : Exception(detail.getString("error")) {
    val code = detail.getString("error")
    val status = if (detail.isNull("status")) null else detail.getInt("status")
}

sealed interface MemohStepUp {
    class Passkey(val respond: suspend (String) -> String) : MemohStepUp
    class Totp(val code: String) : MemohStepUp
    object RequestEmail : MemohStepUp
    class Otp(val code: String) : MemohStepUp
    class Password(val value: String) : MemohStepUp
}

sealed interface MemohCeremony {
    object Login : MemohCeremony
    object StepUp : MemohCeremony
    class Mfa(val ticket: String) : MemohCeremony
    class Register(val nickname: String) : MemohCeremony
}

class MemohReply internal constructor(val raw: JSONObject) {
    class User internal constructor(v: JSONObject) {
        val id = v.stringOrNull("id")
        val displayName = v.stringOrNull("displayName")
        val handle = v.stringOrNull("handle")
        val email = v.stringOrNull("email")
        val avatarUrl = v.stringOrNull("avatarUrl")
        val locale = v.stringOrNull("locale")
    }
    class Tenant internal constructor(v: JSONObject) {
        val id = v.stringOrNull("id")
        val displayName = v.stringOrNull("displayName")
        val slug = v.stringOrNull("slug")
        val suspended = v.optBoolean("suspended")
    }
    class Membership internal constructor(v: JSONObject) {
        val tenant = v.optJSONObject("tenant")?.let(::Tenant)
        val role = v.optJSONObject("member")?.stringOrNull("role")
    }
    class Document internal constructor(v: JSONObject) {
        val type = v.stringOrNull("type")
        val version = v.stringOrNull("version")
        val url = v.stringOrNull("url")
    }
    class Signup internal constructor(v: JSONObject) {
        val email = v.stringOrNull("email")
        val authMethod = v.stringOrNull("authMethod")
        val suggestedDisplayName = v.stringOrNull("suggestedDisplayName")
        val suggestedTenantName = v.stringOrNull("suggestedTenantName")
        val locale = v.stringOrNull("locale")
        val expiresAt = v.stringOrNull("expiresAt")
        val requiredLegalDocuments = v.objects("requiredLegalDocuments", ::Document)
    }
    class Conversation internal constructor(v: JSONObject) {
        val id = v.getString("id")
        val title = v.optString("title")
        val turnClock = v.stringOrNull("turnClock")
        val archivedAt = v.stringOrNull("archivedAt")
        val turnOpen = v.optBoolean("turnOpen")
        val waiting = v.optBoolean("waiting")
        val hasPendingAsk = v.optBoolean("hasPendingAsk")
        val createdAt = v.stringOrNull("created_at")
        val updatedAt = v.stringOrNull("updated_at")
    }
    class Directory internal constructor(v: JSONObject) {
        val items = v.objects("items", ::Conversation)
        val pollMs = if (v.isNull("pollMs")) null else v.getInt("pollMs")
        val removedPins = v.strings("removedPins")
        val failedIds = v.strings("failedIds")
        val nextCursor = v.stringOrNull("next_cursor")
        val previousCursor = v.stringOrNull("prev_cursor")
    }
    class Model internal constructor(v: JSONObject) {
        val providerId = v.getString("providerId")
        val providerName = v.getString("providerName")
        val slug = v.getString("slug")
        val name = v.getString("name")
        val contextWindow = v.stringOrNull("contextWindow")
        val maxOutputTokens = v.stringOrNull("maxOutputTokens")
        val supportsTools = v.opt("supportsTools") as? Boolean
        val supportsVision = v.opt("supportsVision") as? Boolean
        val supportsReasoning = v.opt("supportsReasoning") as? Boolean
        val supportedLevels = v.optJSONObject("effort")?.strings("supportedLevels").orEmpty()
        val defaultLevel = v.optJSONObject("effort")?.stringOrNull("defaultLevel")
        val serviceTiers = v.strings("serviceTiers")
    }
    class Item internal constructor(v: JSONObject) {
        val id = v.stringOrNull("id")
        val name = v.stringOrNull("name")
        val displayName = v.stringOrNull("display_name")
        val userAgentSummary = v.stringOrNull("userAgentSummary")
        val ipMasked = v.stringOrNull("ipMasked")
        val lastSeenAt = v.stringOrNull("lastSeenAt")
        val expiresAt = v.stringOrNull("expiresAt")
        val isCurrent = v.optBoolean("isCurrent")
    }
    val scope = if (raw.isNull("scope")) null else raw.getLong("scope")
    val kind = raw.stringOrNull("kind")
    val path = raw.stringOrNull("path")
    val challengeId = raw.stringOrNull("challengeId")
    val optionsJson = raw.stringOrNull("optionsJson")
    val mfaTicket = raw.stringOrNull("mfaTicket")
    val authorizeUrl = raw.stringOrNull("authorizeUrl")
    val stepUpExpiresAt = raw.stringOrNull("stepUpExpiresAt")
    val activeTenantId = raw.stringOrNull("activeTenantId")
    val tenantId = raw.stringOrNull("tenantId")
    val conversationId = raw.stringOrNull("conversationId")
    val currentSessionId = raw.stringOrNull("currentSessionId")
    val methods = raw.strings("methods")
    val mfaMethods = raw.strings("mfaMethods")
    val authMethods = raw.optJSONObject("capabilities")?.strings("authMethods").orEmpty()
    val requiredLegalDocuments = raw.optJSONObject("capabilities")?.objects("requiredLegalDocuments", ::Document).orEmpty()
    val pendingSignup = raw.optJSONObject("pendingSignup")?.let(::Signup)
    val user = raw.optJSONObject("user")?.let(::User)
    val tenants = raw.objects("tenants", ::Membership)
    val memberships = raw.objects("memberships", ::Membership)
    val directory = raw.optJSONObject("directory")?.let(::Directory)
    val models = raw.objects("models", ::Model)
    val items = raw.objects("items", ::Item)
}

private fun JSONObject.strings(key: String): List<String> =
    optJSONArray(key)?.let { values -> List(values.length()) { values.getString(it) } }.orEmpty()

class MemohLive internal constructor(v: JSONObject) {
    val messageId = v.getString("messageId")
    val phase = v.getString("phase")
    val accepted = v.getBoolean("accepted")
    val configuring = v.getBoolean("configuring")
    val through = v.getString("through")
    val failureNotice = v.stringOrNull("failureNotice")
    val text = v.stringOrNull("text")
    val target = v.optJSONObject("target")?.let(::MemohSettings)
    val slots = v.objects("slots") { slot ->
        MemohSlot(slot.getString("key"), slot.stringOrNull("text"), slot.optJSONObject("tool"), slot.stringOrNull("commit"))
    }
}

class MemohView internal constructor(v: JSONObject) {
    val scope = v.getLong("scope")
    val canSend = v.getBoolean("canSend")
    val canStop = v.getBoolean("canStop")
    val draft = v.getString("draft")
    val live = v.optJSONObject("live")?.let(::MemohLive)
    val phase = live?.phase
    val slots = live?.slots.orEmpty()
    val edits = v.objects("edits") { edit ->
        MemohEdit(edit.getString("source"), edit.getInt("index"), if (edit.isNull("replace")) null else edit.getInt("replace"))
    }
    val confirmSettings = v.getBoolean("confirmSettings")
    val missing = v.getBoolean("missing")
    val state = v.optJSONObject("state")?.let(::MemohState)
    val pendingAsks = v.objects("pendingAsks", ::MemohPendingAsk)
    val nextBefore = v.optJSONObject("nextBefore")?.let(::MemohPosition)
    val recordedMessageIds = v.getJSONArray("recordedMessageIds").let { ids -> List(ids.length()) { ids.getString(it) } }
    val recoverable = v.stringOrNull("recoverable")
    val settlement = v.stringOrNull("settlement")
    val retired = v.stringOrNull("retired")
    val appending = v.getBoolean("appending")
    val stopping = v.getBoolean("stopping")
    val reading = v.getBoolean("reading")
    val older = v.getBoolean("older")
    val failed = v.getBoolean("failed")
    val loaded = v.getBoolean("loaded")
    val fresh = v.getBoolean("fresh")
    val window = v.getLong("window")
}

private fun JSONObject.stringOrNull(key: String) = if (isNull(key)) null else getString(key)

/** Pages share a credential container and connection pool, but never share Rust request IDs. */
class MemohSession private constructor(
    private val base: HttpUrl, private val credentials: MemohCredentialStore?,
    page: MemohClient?, private val parent: MemohSession?,
    private val language: String, private val solveCaptcha: MemohCaptchaSolver?,
    private val bearer: Bearer?,
) : Closeable {
    /** Share revocation across pages. A cleared bearer must never fall back to cookies. */
    private class Bearer(@Volatile var token: String?, val id: String?)
    private val retired get() = bearer != null && bearer.token == null

    constructor(origin: String, credentials: MemohCredentialStore? = null, allowEmulatorHost: Boolean = false,
                language: String = java.util.Locale.getDefault().toLanguageTag(), solveCaptcha: MemohCaptchaSolver? = null,
                bearerToken: String? = null, bearerTokenId: String? = null) :
        this(origin.toHttpUrl().also {
            require(it.isHttps || (allowEmulatorHost && it.host in setOf("127.0.0.1", "localhost", "::1", "10.0.2.2")))
            require(bearerToken == null || (bearerToken.length in 1..4096 && bearerToken.matches(Regex("[A-Za-z0-9._~+/-]+=*"))))
            require(bearerTokenId == null || (bearerToken != null && bearerTokenId.isNotBlank()))
            require(it.username.isEmpty() && it.password.isEmpty() && it.encodedPath == "/" && it.query == null && it.fragment == null)
        }, credentials, null, null, language.also {
            require(it.matches(Regex("[a-zA-Z0-9-]{1,64}")))
        }, solveCaptcha, bearerToken?.let { Bearer(it, bearerTokenId) })

    /** A host store can throw while locked. Acquire native resources only after it succeeds. */
    private val cookies: MutableList<Cookie> = parent?.cookies ?:
        credentials?.takeIf { bearer == null }?.load(base)?.filter(::persistentSession)?.toMutableList() ?: mutableListOf()
    private val http: OkHttpClient = parent?.http ?: OkHttpClient.Builder()
        .followRedirects(false).followSslRedirects(false).retryOnConnectionFailure(false).build()
    /** Watch and observation calls hold dispatcher permits until EOF. Leave unary calls an independent budget. */
    private val streamHttp: OkHttpClient = parent?.streamHttp ?: http.newBuilder()
        .dispatcher(Dispatcher().apply { maxRequestsPerHost = maxRequests })
        .readTimeout(0, TimeUnit.MILLISECONDS).build()
    private val calls: MutableMap<Call, Pair<MemohSession, Long>> = parent?.calls ?: mutableMapOf()
    private val core = page ?: MemohClient()
    private var closed = false
    private val delivery = Any()
    private val observationHandoffs = ConcurrentHashMap<Long, CompletableDeferred<Unit>>()

    /** Stream callbacks and coroutine continuations may arrive on different executors for the same page. */
    private fun publish(update: JSONObject, notify: (JSONObject) -> Unit) =
        synchronized(delivery) { notify(update) }

    private fun local(command: JSONObject): JSONObject {
        if (retired) throw CancellationException()
        val value = JSONObject(core.dispatch(command.toString()))
        if (value.optString("error") == "stale_scope") throw CancellationException()
        check(!value.has("error")) { value.getString("error") }
        return value
    }

    fun identity(scope: Long): MemohIdentity {
        val value = local(JSONObject().put("op", "identity").put("scope", scope))
        return MemohIdentity(value.getLong("scope"), value.getString("userId"), value.getString("tenantId"))
    }

    fun fork(identity: MemohIdentity, management: Boolean): MemohSession =
        fork(identity, if (management) identity.tenantId else null)

    fun fork(identity: MemohIdentity, managementTenant: String? = null): MemohSession {
        val binding = JSONObject().put("scope", identity.scope).put("userId", identity.userId)
            .put("tenantId", managementTenant ?: identity.tenantId).put("management", managementTenant != null)
        if (retired) throw CancellationException()
        return MemohSession(base, credentials, core.fork(binding.toString()), this, language, solveCaptcha, bearer)
    }

    /** Keep the challenge and captured scope across the platform credential prompt. */
    suspend fun passkey(scope: Long, ceremony: MemohCeremony, respond: suspend (String) -> String): MemohReply {
        val begin = execute(when (ceremony) {
            MemohCeremony.Login -> MemohCommand.beginPasskey(scope)
            MemohCeremony.StepUp -> MemohCommand.beginPasskeyStepUp(scope)
            is MemohCeremony.Mfa -> MemohCommand.beginPasskeyMfa(scope, ceremony.ticket)
            is MemohCeremony.Register -> MemohCommand.beginPasskeyRegistration(scope)
        })
        val id = requireNotNull(begin.challengeId)
        val answer = respond(requireNotNull(begin.optionsJson))
        return execute(when (ceremony) {
            MemohCeremony.Login -> MemohCommand.finishPasskey(scope, id, answer)
            MemohCeremony.StepUp -> MemohCommand.finishPasskeyStepUp(scope, id, answer)
            is MemohCeremony.Mfa -> MemohCommand.finishPasskeyMfa(scope, ceremony.ticket, id, answer)
            is MemohCeremony.Register -> MemohCommand.finishPasskeyRegistration(scope, id, ceremony.nickname, answer)
        })
    }

    /** RequestEmail asks the server to send a code and invokes verify again. Only successful
     * verification permits one retry of the original action. Never repeat an ambiguous write. */
    suspend fun execute(command: MemohCommand, verify: (suspend (MemohReply) -> MemohStepUp)? = null): MemohReply {
        val input = if (verify == null) command.fields else JSONObject(command.fields.toString()).put("stepUp", true)
        var reply = perform(input)
        if (verify != null && reply.optBoolean("stepUp")) {
            val scope = reply.getLong("scope")
            var challenge = execute(MemohCommand.beginStepUp(scope))
            var selected = verify(challenge)
            if (selected === MemohStepUp.RequestEmail) {
                require("email_otp" in challenge.methods && challenge.challengeId.isNullOrEmpty())
                challenge = execute(MemohCommand.beginStepUp(scope, preferredMethod = "email_otp"))
                selected = verify(challenge)
            }
            when (val proof = selected) {
                is MemohStepUp.Passkey -> {
                    require("passkey" in challenge.methods)
                    passkey(scope, MemohCeremony.StepUp, proof.respond)
                }
                is MemohStepUp.Otp -> {
                    require("email_otp" in challenge.methods)
                    val id = requireNotNull(challenge.challengeId?.takeIf { it.isNotEmpty() })
                    execute(MemohCommand.verifyStepUp(scope, id, otpCode = proof.code))
                }
                is MemohStepUp.Totp -> {
                    require("totp" in challenge.methods)
                    execute(MemohCommand.verifyStepUp(scope, totpCode = proof.code))
                }
                is MemohStepUp.Password -> {
                    require("password" in challenge.methods)
                    execute(MemohCommand.verifyStepUp(scope, password = proof.value))
                }
                MemohStepUp.RequestEmail -> error("Email verification was already requested")
            }
            reply = perform(command.fields)
        }
        if (reply.has("error")) throw MemohRejection(reply)
        return MemohReply(reply)
    }

    private class Poll(val passive: Boolean) : kotlin.coroutines.AbstractCoroutineContextElement(Key) {
        companion object Key : kotlin.coroutines.CoroutineContext.Key<Poll>
    }

    /** Scope the opt-out to one coroutine, including additional provider pages. */
    suspend fun execute(command: MemohCommand, passive: Boolean): MemohReply =
        kotlinx.coroutines.withContext(Poll(passive)) { execute(command) }

    suspend fun restoreSession(scope: Long): MemohReply {
        val hint = (credentials as? MemohRecoveryStore)?.read(base, "hint")
        val command = JSONObject().put("op", "restoreSession").put("scope", scope)
        if (hint != null) command.put("hint", JSONObject(hint.decodeToString()))
        val reply = perform(command)
        if (reply.has("error")) throw MemohRejection(reply)
        return MemohReply(reply)
    }

    /** Couple the scope check and the write to the same lock as logout. */
    fun saveCheckpoint(scope: Long) = synchronized(cookies) {
        val store = checkNotNull(credentials as? MemohRecoveryStore) { "storage_unavailable" }
        val reply = local(JSONObject().put("op", "checkpoint").put("scope", scope))
        store.write(base, "hint", reply.getJSONObject("hint").toString().encodeToByteArray())
        store.write(base, reply.getString("checkpointKey"), reply.getJSONObject("checkpoint").toString().encodeToByteArray())
    }

    /** Only the current account and tenant can ask the core to resolve a checkpoint key. */
    suspend fun reopen(scope: Long, conversationId: String, onUpdate: (JSONObject) -> Unit = {}): JSONObject {
        val command = JSONObject().put("op", "checkpointKey").put("scope", scope).put("conversationId", conversationId)
        val key = local(command).getString("checkpointKey")
        val data = (credentials as? MemohRecoveryStore)?.read(base, key)
            ?: return open(scope, conversationId, onUpdate = onUpdate)
        return perform(command.put("op", "recover").put("managed", true)
            .put("checkpoint", JSONObject(data.decodeToString())), onUpdate)
    }

    fun transcript(scope: Long, start: Int? = null, limit: Int = 100): MemohTranscript =
        MemohTranscript(local(JSONObject().put("op", "transcript").put("scope", scope)
            .put("start", start).put("limit", limit)))

    /** Render on demand at frame rate. Edits index the ordered slots, including tool replacements. */
    fun view(scope: Long): MemohView {
        val v = local(JSONObject().put("op", "view").put("includeText", true).put("scope", scope))
        return MemohView(v)
    }

    suspend fun open(scope: Long, conversationId: String, fresh: Boolean = false, onUpdate: (JSONObject) -> Unit = {}) =
        perform(JSONObject().put("op", if (fresh) "new" else "open").put("scope", scope)
            .put("managed", true).put("conversationId", conversationId), onUpdate)

    suspend fun send(scope: Long, messageId: String, text: String, providerId: String? = null, model: String? = null,
                     onUpdate: (JSONObject) -> Unit = {}) =
        perform(JSONObject().put("op", "send").put("scope", scope).put("messageId", messageId)
            .put("text", text).put("providerId", providerId).put("model", model), onUpdate)

    suspend fun stop(scope: Long) = perform(JSONObject().put("op", "stop").put("scope", scope))

    /** Do not persist a login challenge, even if it has an explicit expiry. */
    private fun persistentSession(cookie: Cookie): Boolean {
        if (!cookie.httpOnly || !cookie.persistent || cookie.expiresAt <= System.currentTimeMillis()
            || cookie.domain != base.host || cookie.path != "/") return false
        return if (base.isHttps) cookie.secure && cookie.hostOnly && cookie.name == "__Host-memoh_sid" else cookie.name == "memoh_sid"
    }

    /** Only network I/O failures may enter the transport retry path. */
    private inline fun writeStore(write: () -> Unit) {
        try {
            write()
        } catch (failure: CancellationException) {
            throw failure
        } catch (failure: Exception) {
            throw IllegalStateException("storage_unavailable", failure)
        }
    }

    /** Commit the new jar under the shared lock only after the store accepts it. */
    private fun applyCookies(incoming: List<Cookie>) {
        if (incoming.isEmpty()) return
        val updated = cookies.toMutableList()
        for (cookie in incoming) {
            updated.removeAll { it.name == cookie.name && it.domain == cookie.domain && it.path == cookie.path }
            if (cookie.expiresAt > System.currentTimeMillis()) updated.add(cookie)
        }
        writeStore { credentials?.save(base, updated.filter(::persistentSession)) }
        cookies.clear()
        cookies.addAll(updated)
    }

    /** Erase recovery data even if the credential store rejects the empty cookie list. */
    private fun clearCredentials(erase: Boolean = false) = synchronized(cookies) {
        cookies.clear()
        try {
            if (bearer == null) credentials?.save(base, emptyList())
            else bearer.token = null
        } finally {
            val store = credentials as? MemohRecoveryStore
            if (erase) store?.erase(base) else store?.write(base, "hint", null)
        }
    }

    /** A page may start following from the first snapshot while WatchTurn still owns Observe. */
    suspend fun follow(scope: Long, onUpdate: (JSONObject) -> Unit) {
        observationHandoffs[scope]?.await()
        observe(scope, onUpdate)
    }

    /** A superseded read is recoverable only while the caller and the original scope remain active. */
    private suspend fun observe(scope: Long, onUpdate: (JSONObject) -> Unit) {
        val command = JSONObject().put("op", "follow").put("scope", scope)
        while (true) {
            val page = try {
                perform(command, onUpdate)
            } catch (e: CancellationException) {
                currentCoroutineContext().ensureActive()
                val binding = identity(scope)
                if (binding.scope != scope || binding.userId.isEmpty()) throw e
                continue
            }
            when {
                page.optBoolean("coalesced") -> delay(80)
                page.has("history") -> publish(page, onUpdate)
                page.optBoolean("revoked") -> return
                page.has("error") -> { publish(page, onUpdate); return }
                else -> return
            }
        }
    }

    private fun active(id: Long) = synchronized(cookies) {
        !closed && !retired && JSONObject(core.dispatch("""{"op":"active","id":$id}""")).optBoolean("active")
    }

    private fun cancelStale() = synchronized(cookies) {
        calls.forEach { (call, owner) -> if (!owner.first.active(owner.second)) call.cancel() }
    }

    /** Serialize invalidation and store replacement with login, including transport failure. */
    private fun feed(id: Long, status: Int, bytes: ByteArray, end: Boolean, deleting: Boolean = false) = synchronized(cookies) {
        if (!active(id)) throw CancellationException()
        val result = JSONObject(core.feed(id, status, bytes, end))
        if (result.has("removeCheckpoint")) {
            writeStore { (credentials as? MemohRecoveryStore)?.write(base, result.getString("checkpointKey"), null) }
        }
        val error = result.optString("error")
        val deleted = deleting && result.optBoolean("accountDeleted")
        if (deleted || error == "signed_out" || error == "account_changed" ||
            (bearer != null && (error == "iam.user_inactive" || result.optBoolean("retiredBearer")))) {
            calls.forEach { (call, owner) -> if (owner.first !== this || owner.second != id) call.cancel() }
            writeStore { clearCredentials(erase = deleted) }
        }
        if (error == "stale_request" || error == "stale_scope") throw CancellationException()
        result
    }

    /** Only a definitive challenge rejection may request another proof. A policy refresh
     * cannot replay a write if the action disappears or the account has changed. */
    suspend fun perform(command: JSONObject, onUpdate: (JSONObject) -> Unit = {}): JSONObject {
        val notify: (JSONObject) -> Unit = { publish(it, onUpdate) }
        val input = JSONObject(command.toString())
        var result = attempt(input, notify)
        val solver = solveCaptcha ?: return result
        val used = mutableSetOf<String>()
        var refreshed = false
        while (result.optString("error") == "captcha_required" || result.optBoolean("retryCaptcha")) {
            val scope = result.getLong("scope")
            if (result.optBoolean("retryCaptcha") && !refreshed) {
                val site = attempt(JSONObject().put("op", "site"), notify)
                if (site.has("error")) return site
                refreshed = true
            }
            val available = local(JSONObject().put("op", "captcha").put("intent", input.getString("op"))
                .put("scope", scope).put("tried", org.json.JSONArray(used.toList())))
            if (available.getLong("scope") != scope) throw CancellationException()
            val policy = available.optJSONObject("challenge") ?: return result
            val challenge = MemohCaptchaChallenge(policy.getString("action"), policy.objects("providers") {
                MemohCaptchaProvider(it.getString("provider"), it.optString("siteKey"), it.stringOrNull("scriptOrigin"))
            })
            val proof = solver(challenge)
            currentCoroutineContext().ensureActive()
            require(challenge.providers.any { it.provider == proof.provider } && used.add(proof.provider))
            input.put("captcha", JSONObject().put("scope", scope).put("provider", proof.provider)
                .put("token", proof.token).put("action", challenge.action))
            result = attempt(input, notify)
        }
        return result
    }

    /** Reserve Observe before publishing the snapshot, then start it after the callback.
     * Waiting on a separate signal keeps an early page listener from starting the lazy job. */
    private suspend fun attempt(command: JSONObject, onUpdate: (JSONObject) -> Unit): JSONObject = supervisorScope {
        var observation: Job? = null
        try {
            drive(command, onUpdate) { scope ->
                observation ?: async(start = CoroutineStart.LAZY) {
                    try {
                        observe(scope, onUpdate)
                    } catch (cancelled: CancellationException) {
                        throw cancelled
                    } catch (_: Exception) {
                        onUpdate(JSONObject().put("scope", scope).put("error", "observation_failed"))
                    }
                }.also { job ->
                    observation = job
                    val handoff = CompletableDeferred<Unit>()
                    observationHandoffs[scope] = handoff
                    job.invokeOnCompletion {
                        observationHandoffs.remove(scope, handoff)
                        handoff.complete(Unit)
                    }
                }
            }
        } finally {
            observation?.cancelAndJoin()
        }
    }

    private suspend fun drive(command: JSONObject, onUpdate: (JSONObject) -> Unit, prepareObservation: (Long) -> Job): JSONObject {
        currentCoroutineContext().ensureActive()
        val admission = if (command.optString("op") == "send") JSONObject().put("admitted", true)
            .put("scope", command.opt("scope")).put("messageId", command.opt("messageId")) else null
        val logout = command.getString("op") == "logout"
        val exiting = logout || command.getString("op") == "invalidate"
        var storageFailure: Exception? = null
        val initial = synchronized(cookies) {
            if (retired && !(parent == null && exiting)) throw CancellationException()
            if (logout && bearer != null) command.put("op", "invalidate")
            if (command.getString("op") == "revokePersonalToken") {
                command.put("retireBearer", bearer != null &&
                    (bearer.id == null || bearer.id.equals(command.optString("tokenId"), ignoreCase = true)))
            }
            val plan = JSONObject(core.dispatch(command.toString()))
            val outgoing = if (logout && plan.has("request")) cookies.toList() else null
            if (exiting && !plan.has("error")) {
                try {
                    writeStore { clearCredentials(erase = true) }
                } catch (error: Exception) {
                    // The captured cookie must still reach Logout when the local store is unavailable.
                    storageFailure = error
                }
            }
            plan to outgoing
        }
        var result = initial.first
        cancelStale()
        try {
            while (result.has("request")) {
                val plan = result.getJSONObject("request")
                val id = plan.getLong("id")
                var started = false
                try {
                    if (admission != null && result.optBoolean("admitted")) onUpdate(admission)
                    result.optJSONObject("snapshot")?.let {
                        val observer = if (plan.getString("path").endsWith("/WatchTurn")) prepareObservation(it.getLong("scope")) else null
                        onUpdate(it)
                        observer?.start()
                    }
                    delay(plan.getLong("delayMs"))
                    currentCoroutineContext().ensureActive()
                    if (!active(id)) throw CancellationException()
                    val path = plan.getString("path")
                    require(path.matches(Regex("""/memoh\.[A-Za-z0-9.]+/[A-Za-z0-9]+""")))
                    val url = requireNotNull(base.resolve(path))
                    require(url.host == base.host && url.port == base.port && url.scheme == base.scheme)
                    val body = Base64.getDecoder().decode(plan.getString("bodyBase64"))
                    val builder = Request.Builder().url(url).header("Accept-Language", language)
                        .post(body.toRequestBody())
                    val headers = plan.getJSONObject("headers")
                    headers.keys().forEach { key -> builder.header(key, headers.getString(key)) }
                    if (currentCoroutineContext()[Poll]?.passive == true && (
                        (command.optString("op") == "directory" && !command.optBoolean("more") &&
                            (path == "/memoh.agentsession.v1.AgentObservationService/ListConversations" ||
                                path == "/memoh.agentsession.v1.AgentChatService/GetConversation")) ||
                        (command.optString("op") == "providers" && path == "/memoh.llmrequests.v1.LlmProviderService/ListProviders")
                    )) {
                        builder.header("X-Memoh-Session-Activity", "passive")
                    }
                    val transport = if (path.endsWith("/WatchTurn") || path.endsWith("/Observe")) streamHttp else http
                    val call = synchronized(cookies) {
                        if (!active(id)) throw CancellationException()
                        if (admission != null && path.endsWith("/SubmitControl") && credentials is MemohRecoveryStore) {
                            try {
                                saveCheckpoint(command.getLong("scope"))
                            } catch (cancelled: CancellationException) {
                                throw cancelled
                            } catch (failure: Exception) {
                                throw MemohCheckpointFailure(failure)
                            }
                        }
                        if (bearer != null) {
                            builder.removeHeader("Cookie").header("Authorization", "Bearer ${checkNotNull(bearer.token)}")
                        } else {
                            val matching = (initial.second ?: cookies).filter { it.matches(url) && it.expiresAt > System.currentTimeMillis() }
                            if (matching.isNotEmpty()) builder.header("Cookie", matching.joinToString("; ") { "${it.name}=${it.value}" })
                        }
                        transport.newCall(builder.build()).also { calls[it] = this to id }
                    }
                    if (!active(id)) throw CancellationException()
                    started = true
                    result = execute(call, id, onUpdate)
                } catch (e: Exception) {
                    synchronized(cookies) { if (!closed) core.dispatch("""{"op":"cancel","id":$id,"started":$started}""") }
                    throw e
                } finally {
                    synchronized(cookies) { calls.entries.removeAll { it.value.first === this && it.value.second == id } }
                }
            }
            storageFailure?.let { throw it }
            if (admission != null && result.optBoolean("admitted")) onUpdate(admission)
            if (result.optString("error") in setOf("stale_scope", "stale_request")) throw CancellationException()
            return result
        } finally {
            cancelStale()
        }
    }

    /** Keep Rust's settlement and retry decisions. Never forward the exception text or address. */
    private fun transportFailure(id: Long, error: IOException): JSONObject {
        val reply = feed(id, 0, byteArrayOf(), true)
        if (reply.optString("error") == "http_error" && reply.optInt("status", -1) == 0) {
            reply.put("transportCause", when (error) {
                is java.net.UnknownHostException -> "dns"
                is java.net.SocketTimeoutException -> "timeout"
                is javax.net.ssl.SSLException -> "tls"
                is java.net.ConnectException, is java.net.NoRouteToHostException -> "connect"
                else -> "io"
            })
        }
        return reply
    }

    /** The callback runs on OkHttp's dispatcher. Switch to the UI dispatcher before painting. */
    private suspend fun execute(call: Call, id: Long, update: (JSONObject) -> Unit): JSONObject =
        suspendCancellableCoroutine { continuation ->
            continuation.invokeOnCancellation { call.cancel() }
            call.enqueue(object : Callback {
                override fun onFailure(call: Call, e: IOException) {
                    if (continuation.isActive) continuation.resumeWith(runCatching {
                        if (!active(id)) throw CancellationException()
                        transportFailure(id, e)
                    })
                }

                override fun onResponse(call: Call, response: Response) {
                    val result = runCatching {
                        response.use {
                            val path = it.request.url.encodedPath
                            val deleting = path.endsWith("/DeleteMyAccount")
                            synchronized(cookies) {
                                if (!active(id)) throw CancellationException()
                                // Let the core revoke expired sessions before any fallible storage operation.
                                if (it.isSuccessful && bearer == null && !deleting && !path.endsWith("/Logout")) {
                                    applyCookies(Cookie.parseAll(it.request.url, it.headers))
                                }
                            }
                            val input = requireNotNull(it.body).byteStream()
                            val buffer = ByteArray(8192)
                            while (continuation.isActive) {
                                val count = input.read(buffer)
                                val chunk = if (count < 0) byteArrayOf() else buffer.copyOf(count)
                                val next = feed(id, it.code, chunk, count < 0, deleting)
                                if (next.optBoolean("revoked")) update(next)
                                if (next.has("request")) cancelStale()
                                next.optJSONArray("changes")?.takeIf { it.length() > 0 }?.let { changes ->
                                    update(JSONObject().put("scope", next.getLong("scope"))
                                        .put("changes", changes).putOpt("textSlots", next.optJSONArray("textSlots")))
                                }
                                if (count < 0 || next.optBoolean("ended") || next.has("request") || next.has("error")) return@use next
                            }
                            throw CancellationException()
                        }
                    }.recoverCatching { error ->
                        if (error !is IOException || !continuation.isActive) throw error
                        if (!active(id)) throw CancellationException()
                        transportFailure(id, error)
                    }
                    if (continuation.isActive) continuation.resumeWith(result)
                }
            })
        }

    override fun close() {
        synchronized(cookies) {
            if (closed) return
            closed = true
            core.close()
            cancelStale()
            if (parent == null) {
                bearer?.token = null
                cookies.clear()
                for (transport in listOf(http, streamHttp)) {
                    transport.dispatcher.cancelAll()
                    transport.dispatcher.executorService.shutdown()
                }
                http.connectionPool.evictAll()
            }
        }
    }
}
