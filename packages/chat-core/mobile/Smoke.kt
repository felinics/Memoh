package org.memoh.client

import java.io.File
import java.util.Base64
import java.util.concurrent.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.async
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.runBlocking
import okhttp3.Cookie
import okhttp3.HttpUrl
import org.json.JSONArray
import org.json.JSONObject

/** Read intents only. Kotlin owns HTTP, cookies, streaming and cancellation. */
fun main(args: Array<String>) = runBlocking {
    require(args.first().startsWith("http://127.0.0.1:"))
    if (args.size == 3) {
        val marker = File(args.last())
        val mode = args[1].removePrefix("--store-")
        val credentials = object : MemohRecoveryStore {
            private fun entry(key: String) = File(marker.path + if (key == "hint") ".hint" else ".chat")
            override fun read(origin: HttpUrl, key: String) = entry(key).takeIf(File::exists)?.readBytes()
            override fun write(origin: HttpUrl, key: String, value: ByteArray?) {
                if (mode == "checkpoint" && key != "hint" && value == null) throw java.io.IOException("locked")
                if (value == null) entry(key).delete() else entry(key).writeBytes(value)
            }
            override fun erase(origin: HttpUrl) {
                entry("hint").delete()
                entry("page").delete()
            }
            override fun load(origin: HttpUrl): List<Cookie> =
                if (marker.exists() && marker.readText() == "present")
                    listOfNotNull(Cookie.parse(origin, "memoh_sid=local; Path=/; HttpOnly; Max-Age=3600"))
                else emptyList()
            override fun save(origin: HttpUrl, cookies: List<Cookie>) {
                if (mode in listOf("cookie", "login", "locked") || mode.startsWith("expired") || mode.endsWith("logout"))
                    throw java.io.IOException("locked")
                if (args[1] == "--retired" && cookies.isEmpty()) error("store unavailable")
                check(cookies.all { it.name == "memoh_sid" }) { "Unexpected credential in persistent store" }
                marker.writeText(if (cookies.any { it.name == "memoh_sid" }) "present" else "empty")
            }
        }
        if (args[1].startsWith("--store-")) {
            MemohSession(args.first(), credentials, allowEmulatorHost = true).use { client ->
                check(client.perform(JSONObject().put("op", "protocol").put("streamService", true)).getBoolean("streamService"))
                val scope = if (mode == "login") 0L else checkNotNull(client.restoreSession(0).scope)
                val identity = if (mode.startsWith("expired")) client.identity(scope) else null
                val page = identity?.let { client.fork(it) }
                val hint = File(marker.path + ".hint")
                hint.writeText("tenant")
                val draft = File(marker.path + ".chat")
                draft.writeText("saved")
                val command = when (mode) {
                    "login" -> MemohCommand.login(scope, email = "local@example.invalid", password = "fixture")
                    "cookie", "saved", "expired", "expired-cookie" -> MemohCommand.devices(scope)
                    "checkpoint" -> MemohCommand.deleteSession(scope, "00000000-0000-4000-8000-000000000001")
                    "logout", "ok-logout", "failed-logout" -> MemohCommand.logout(scope)
                    else -> MemohCommand.deleteAccount(scope)
                }
                val result = runCatching { client.execute(command) }
                val error = result.exceptionOrNull()
                when (mode) {
                    "saved" -> result.getOrThrow()
                    "delete" -> check(checkNotNull(result.getOrThrow().scope) != scope)
                    "denied" -> check(error is MemohRejection && error.status == 403)
                    else -> check(error is IllegalStateException && error.message == "storage_unavailable") { "$mode: $error" }
                }
                if (page != null) {
                    page.use { check(runCatching { it.identity(0) }.exceptionOrNull() is CancellationException) }
                    check(runCatching { client.fork(identity).close() }.exceptionOrNull() is CancellationException)
                    check(!hint.exists())
                }
                if (mode in listOf("login", "cookie", "saved", "expired-cookie")) client.execute(MemohCommand.site(scope))
                check(draft.exists() == (mode !in listOf("delete", "locked") && !mode.endsWith("logout")))
            }
            return@runBlocking
        }
        if (args[1] == "--retired") {
            MemohSession(args.first(), credentials, allowEmulatorHost = true).use { client ->
                val draft = File(marker.path + ".chat")
                draft.writeText("saved")
                val failure = runCatching { client.perform(JSONObject().put("op", "invalidate")) }.exceptionOrNull()
                check(failure?.message == "storage_unavailable" && failure.cause?.message == "store unavailable" && !draft.exists()) {
                    "Incomplete recovery cleanup"
                }
            }
            MemohSession(args.first(), credentials, allowEmulatorHost = true, bearerToken = "fixture").use { client ->
                for (op in listOf("invalidate", "logout", "invalidate")) {
                    File(marker.path + ".chat").writeText("saved")
                    check(!client.perform(JSONObject().put("op", op)).has("error"))
                    check(!File(marker.path + ".chat").exists())
                }
            }
            return@runBlocking
        }
        MemohSession(args.first(), credentials, allowEmulatorHost = true, language = "zh-CN", solveCaptcha = { challenge ->
            check(challenge.action == "otp")
            val key = challenge.providers.first()
            check(key.siteKey == "fixture")
            MemohCaptchaProof(key.provider, "proof-" + key.provider)
        }).use { session ->
            if (args[1] == "--stepup") {
                val active = requireNotNull(session.restoreSession(0).scope)
                repeat(5) { index ->
                    session.execute(MemohCommand.changePassword(active, newPassword = "synthetic-new-value")) { step ->
                        when {
                            index == 0 && step.methods == listOf("totp") -> MemohStepUp.Totp("123456")
                            index == 1 && step.methods == listOf("password", "email_otp") -> MemohStepUp.Password("synthetic-password")
                            index == 2 && step.methods == listOf("password", "email_otp") -> MemohStepUp.RequestEmail
                            index in 2..3 && step.methods == listOf("email_otp") && step.challengeId != null -> MemohStepUp.Otp("654321")
                            index == 4 && step.methods == listOf("passkey") -> MemohStepUp.Passkey { "{}" }
                            else -> error("Unexpected verification method")
                        }
                    }
                }
            } else if (args[1] == "--seed") {
                var scope = 0L
                generateSequence(::readlnOrNull).forEach { line ->
                    val reply = session.perform(JSONObject(line))
                    check(!reply.has("error"))
                    scope = reply.optLong("scope", scope)
                }
                session.fork(session.identity(scope)).use { page ->
                    val opened = page.open(0, "00000000-0000-4000-8000-000000000009", fresh = true)
                    val active = opened.getLong("scope")
                    page.execute(MemohCommand.draft(active, "Synthetic draft ☕ 🐾"))
                    page.saveCheckpoint(active)
                }
            } else if (args[1] in listOf("--denied", "--missing", "--overlap", "--background", "--join", "--handoff", "--reopen", "--external")) {
                val mode = args[1]
                if (mode == "--background" || mode == "--external") {
                    check(session.perform(JSONObject().put("op", "protocol").put("streamService", true)).getBoolean("streamService"))
                }
                val auth = session.perform(JSONObject().put("op", "me"))
                val identity = session.identity(auth.getLong("scope"))
                val conversation = "00000000-0000-4000-8000-000000000001"
                session.fork(identity).use { page ->
                    if (mode == "--external") {
                        val scope = page.open(0, conversation).getLong("scope")
                        val rows = page.transcript(scope).items
                        check(rows.size == 4 && rows.take(3).all {
                            it.source == "history" && it.event == "externalEvent" && it.kind == "externalEvent" &&
                                it.text == null && it.user == null
                        })
                        val event = requireNotNull(rows[0].externalEvent)
                        check(event.source == "execution" && event.eventId == "exec_same" && event.text == "inspect")
                        val file = event.attachments.single()
                        check(file.kind == "file" && file.name == "log.txt" && file.mimeType == "text/plain")
                        check(file.storageKey == "logs/1" && file.sizeBytes == "9007199254740993")
                        val image = requireNotNull(rows[1].externalEvent)
                        check(image.text == null && image.attachments.single().url == "data:image/png;base64,iVBORw0KGgo=")
                        val old = requireNotNull(rows[2].externalEvent)
                        check(old.text == "legacy" && old.attachments.isEmpty())
                        check(rows.last().text == "answer" && rows.last().externalEvent == null)
                    } else if (mode == "--handoff" || mode == "--reopen") {
                        val restore = mode == "--reopen"
                        val initial = if (restore) {
                            val seed = page.open(0, conversation).getLong("scope")
                            page.execute(MemohCommand.draft(seed, "saved"))
                            page.saveCheckpoint(seed)
                            seed
                        } else 0L
                        val ready = CompletableDeferred<Long>()
                        val attached: (JSONObject) -> Unit = { update ->
                            if (update.has("changes")) ready.complete(update.getLong("scope"))
                        }
                        val opening = async {
                            if (restore) page.reopen(initial, conversation, attached)
                            else page.open(initial, conversation, onUpdate = attached)
                        }
                        val scope = ready.await()
                        val remote = CompletableDeferred<Unit>()
                        fun follow() = async(start = kotlinx.coroutines.CoroutineStart.UNDISPATCHED) {
                            page.follow(scope) { update ->
                                if (update.optLong("scope") == scope && update.optJSONArray("changes")
                                        ?.optJSONObject(0)?.optJSONObject("value")?.optString("turnClock") == "3") remote.complete(Unit)
                            }
                            error("Page observation ended before cancellation")
                        }
                        val early = if (restore) null else follow()
                        session.execute(MemohCommand.me(identity.scope))
                        check(opening.await().getLong("scope") == scope)
                        val listener = early ?: follow()
                        try {
                            remote.await()
                            val view = page.view(scope)
                            check(view.state?.turnClock == "3" && view.live == null)
                            if (restore) check(view.draft == "saved")
                        } finally {
                            listener.cancel()
                            listener.join()
                        }
                    } else if (mode == "--join") {
                        val opened = CompletableDeferred<Long>()
                        val watch = async { page.open(0, conversation) { opened.complete(it.getLong("scope")) } }
                        try {
                            val scope = opened.await()
                            repeat(2) {
                                val message = java.util.UUID.randomUUID().toString()
                                val admitted = mutableListOf<String>()
                                val reply = page.send(scope, message, "append") {
                                    if (it.optBoolean("admitted")) admitted.add(it.getString("messageId"))
                                }
                                check(!reply.has("error") && admitted == listOf(message))
                                check(page.view(scope).live?.messageId == "00000000-0000-4000-8000-000000000005")
                            }
                        } finally {
                            watch.cancel()
                            watch.join()
                        }
                    } else if (mode == "--missing" || mode == "--denied") {
                        val revoked = CompletableDeferred<Int>()
                        val opened = async {
                            page.open(0, conversation) { if (it.optBoolean("revoked")) check(revoked.complete(it.getInt("status"))) }
                        }
                        opened.join()
                        check(opened.isCancelled && revoked.isCompleted)
                        check(revoked.await() == if (mode == "--denied") 403 else 404)
                    } else {
                        val scope = page.open(0, conversation).getLong("scope")
                        val timeline = page.transcript(scope, limit = 2)
                        check(timeline.start + timeline.items.size == timeline.total)
                        check(timeline.items.first().kind == "reply" && timeline.items.first().pos?.commitIndex != null)
                        if (mode != "--background") check(timeline.items.last().kind == "outcome")
                        val saved = page.view(scope)
                        check(saved.loaded && saved.state?.turnClock == "9007199254740993" && !saved.reading)
                        check(saved.nextBefore?.commitIndex == if (mode == "--background") "9007199254750961" else "9007199254750972")
                        if (mode == "--background") {
                            val ask = saved.pendingAsks.single()
                            check(ask.askId == "9007199254740994" && ask.questions.single().isSecret)
                            val other = "00000000-0000-4000-8000-000000000007"
                            session.fork(identity, managementTenant = other).use { admin ->
                                val deletion = admin.perform(JSONObject().put("op", "deleteSession").put("scope", 0).put("conversationId", conversation))
                                check(deletion.getString("checkpointKey").contains(other) && page.view(scope).canSend)
                            }
                        } else {
                            val observe = async { page.perform(JSONObject().put("op", "observe").put("scope", scope)) }
                            check(page.perform(JSONObject().put("op", "history").put("scope", scope)).has("history"))
                            val terminal = observe.await()
                            check(terminal.getBoolean("coalesced") && terminal.getBoolean("ended"))
                        }
                    }
                }
            } else if (args[1] == "--authfaults") {
                suspend fun call(op: String, fields: JSONObject = JSONObject()) = session.perform(fields.put("op", op))
                session.execute(MemohCommand.site(0))
                val email = "test@example.invalid"
                val otp = session.execute(MemohCommand.sendCode(0, email = email))
                val auth = session.execute(MemohCommand.verifyCode(0, email = email, challengeId = otp.challengeId, code = "123456"))
                check(auth.kind == "mfa" && auth.mfaTicket == "fixture")
                val challenge = JSONObject().put("mfaTicket", auth.mfaTicket)
                val rejected = call("verifyMfa", challenge.put("totpCode", "bad"))
                check(rejected.getString("error") == "iam.mfa_invalid" && rejected.getInt("status") == 401)
                val login = session.execute(MemohCommand.verifyMfa(0, mfaTicket = auth.mfaTicket, totpCode = "654321"))
                check(login.user?.id == "u" && login.kind == "authenticated" && login.tenants.first().tenant?.id == login.activeTenantId)
                val identity = session.identity(requireNotNull(login.scope))
                session.fork(identity).use { page ->
                    val scope = JSONObject().put("scope", identity.scope)
                    check(call("changePassword", scope).getString("error") == "iam.invalid_credentials")
                    check(call("me", scope).has("user") && page.identity(0).userId == "u")
                    session.execute(MemohCommand.revokeDevice(identity.scope, sessionId = "device")) { step ->
                        check(step.methods == listOf("passkey"))
                        MemohStepUp.Passkey { options ->
                            check(options == """{"challenge":"local"}""")
                            """{"id":"local"}"""
                        }
                    }
                    val list = requireNotNull(session.execute(MemohCommand.directory(identity.scope)).directory)
                    check(list.items.single().title == "Synthetic" && list.pollMs == 15000)
                    check(call("devices", scope).getString("error") == "signed_out")
                    check(runCatching { page.identity(0) }.isFailure)
                }
            } else if (args[1] == "--capacity") {
                val identity = session.identity(session.perform(JSONObject().put("op", "me")).getLong("scope"))
                val pages = List(6) { session.fork(identity) }
                val scopes = pages.map { it.open(0, java.util.UUID.randomUUID().toString()).getLong("scope") }
                val ready = pages.map { CompletableDeferred<Unit>() }
                val waits = pages.mapIndexed { index, page -> async {
                    page.perform(JSONObject().put("op", "observe").put("scope", scopes[index])) {
                        if (it.has("changes")) ready[index].complete(Unit)
                    }
                } }
                try {
                    withTimeout(2500) {
                        ready.take(5).forEach { it.await() }
                        val me = session.perform(JSONObject().put("op", "me").put("scope", identity.scope))
                        check(me.has("user"))
                        ready.last().await()
                    }
                } finally {
                    waits.forEach { it.cancel() }
                    waits.forEach { it.join() }
                    pages.forEach { it.close() }
                }
            } else if (args[1] == "--switch") {
                val auth = session.perform(JSONObject().put("op", "me"))
                val scope = auth.getLong("scope")
                session.fork(session.identity(scope)).use { page ->
                    val receipt = page.open(0, "00000000-0000-4000-8000-000000000001").getLong("scope")
                    val observation = async { page.follow(receipt) {} }
                    check(session.perform(JSONObject().put("op", "me").put("scope", scope)).has("user"))
                    val other = "00000000-0000-4000-8000-000000000007"
                    val changed = session.perform(JSONObject().put("op", "selectTenant").put("scope", scope).put("tenantId", other))
                    check(changed.getString("tenantId") == other)
                    observation.join()
                    check(observation.isCancelled && runCatching { page.view(receipt) }.isFailure)
                }
            } else if (args[1] == "--race") {
                val auth = session.perform(JSONObject().put("op", "me"))
                val image = Base64.getEncoder().encodeToString(ByteArray(1024 * 1024) { 0xfa.toByte() })
                val profile = session.perform(JSONObject().put("op", "uploadAvatar").put("scope", auth.getLong("scope"))
                    .put("contentType", "image/png").put("imageData", image))
                check(profile.has("user"))
                val identity = session.identity(auth.getLong("scope"))
                val sibling = session.fork(identity, management = true)
                session.fork(identity).use { page ->
                    val next = page.open(0, "00000000-0000-4000-8000-000000000005", true).getLong("scope")
                    val record = File(marker.path + ".chat")
                    check(record.mkdir())
                    try {
                        page.send(next, "00000000-0000-4000-8000-000000000004", "Hello",
                            "00000000-0000-4000-8000-000000000003", "fixture")
                        error("Submitted despite checkpoint failure")
                    } catch (_: MemohCheckpointFailure) {
                        val unsent = page.view(next)
                        check(unsent.canSend && unsent.draft == "Hello" && unsent.live == null)
                    }
                    check(record.delete())
                    val accepted = CompletableDeferred<Unit>()
                    val resumed = CompletableDeferred<Unit>()
                    val live = CompletableDeferred<Unit>()
                    val append = CompletableDeferred<Unit>()
                    val sending = async {
                        page.send(next, "00000000-0000-4000-8000-000000000006", "Hello",
                            "00000000-0000-4000-8000-000000000003", "fixture") { update ->
                            if (update.optBoolean("admitted")) accepted.complete(Unit)
                            update.optJSONArray("textSlots")?.let { slots ->
                                val changes = update.getJSONArray("changes")
                                check(slots.length() == changes.length() && slots.length() > 0)
                                for (i in 0 until slots.length()) check(slots.getInt(i) == changes.getJSONObject(i).getInt("slot"))
                                append.complete(Unit)
                            }
                            if (!live.isCompleted && update.toString().contains("chunk 0 ")) {
                                val view = page.view(next)
                                val reply = requireNotNull(view.live)
                                check(reply.target?.model == "fixture" && reply.accepted)
                                check(view.slots.any { it.text?.contains("chunk 0 ") == true })
                                check(view.edits.any { it.source == "Preview" })
                                live.complete(Unit)
                            }
                        }
                    }
                    accepted.await()
                    val checkpoint = JSONObject(record.readText())
                    val receipt = checkpoint.getJSONArray("inputs").getJSONObject(0)
                    check(receipt.getString("messageId") == "00000000-0000-4000-8000-000000000006")
                    check(receipt.getString("text") == "Hello" && checkpoint.getString("text").isEmpty())
                    val follow = async {
                        page.follow(next) { update ->
                            val changes = update.optJSONArray("changes") ?: return@follow
                            for (i in 0 until changes.length()) {
                                val event = changes.getJSONObject(i)
                                if (event.getString("kind") != "state") continue
                                val state = event.getJSONObject("value")
                                if (state.getBoolean("initialized") && !state.getBoolean("turnOpen") &&
                                    state.getString("phase").isEmpty()) resumed.complete(Unit)
                            }
                        }
                    }
                    check(sending.await().toString().contains("SAVEDEND"))
                    check(live.isCompleted && append.isCompleted && follow.isActive)
                    resumed.await()
                    val settled = page.view(next)
                    check(settled.canSend && settled.settlement == "completed" && sibling.identity(0).userId == identity.userId)
                    check(!session.perform(JSONObject().put("op", "logout")).has("error"))
                    follow.join()
                    check(follow.isCancelled && runCatching { sibling.view(0) }.isFailure)
                }
                sibling.close()
            } else {
                val auth = session.restoreSession(0).raw
                session.fork(session.identity(auth.getLong("scope"))).use { stored ->
                    val draft = stored.reopen(0, "00000000-0000-4000-8000-000000000009")
                    check(draft.getString("draft") == "Synthetic draft ☕ 🐾")
                }
                val page = session.perform(JSONObject().put("op","open").put("managed",true)
                    .put("conversationId","00000000-0000-4000-8000-000000000001").put("scope",auth.getLong("scope")))
                val scope = page.getLong("scope")
                val first = CompletableDeferred<Unit>()
                val observation = async {
                    var refreshed = false
                    session.follow(scope) { update ->
                        if (update.has("history")) refreshed = update.toString().contains("Refreshed while observing")
                        if (update.has("changes")) {
                            check(refreshed)
                            first.complete(Unit)
                        }
                    }
                }
                first.await()
                val next = session.perform(JSONObject().put("scope",scope).put("op","new")
                    .put("conversationId","00000000-0000-4000-8000-000000000005")).getLong("scope")
                observation.join()
                check(observation.isCancelled)
                val accepted = CompletableDeferred<Unit>()
                val sending = async {
                    val send = JSONObject().put("op","send").put("scope",next).put("text","Hello")
                        .put("messageId","00000000-0000-4000-8000-000000000006")
                        .put("providerId","00000000-0000-4000-8000-000000000003").put("model","fixture")
                    session.perform(send) { if (it.optBoolean("admitted")) accepted.complete(Unit) }
                }
                accepted.await()
                val firstPage = session.perform(JSONObject().put("scope", next).put("op","follow"))
                check(firstPage.getJSONObject("state").getBoolean("canAppend"))
                check(session.perform(JSONObject().put("scope",next).put("op","view")).getBoolean("canSend"))
                check(sending.await().toString().contains("SAVEDEND"))
                check(!session.perform(JSONObject().put("op","logout")).has("error"))
            }
        }
        return@runBlocking
    }
    var sawText = false
    var sawTool = false
    MemohSession(args.single(), allowEmulatorHost = true).use { session ->
        generateSequence(::readlnOrNull).forEach { input ->
            val events = JSONArray()
            val result = session.perform(JSONObject(input)) { update ->
                val changes = update.optJSONArray("changes") ?: return@perform
                for (i in 0 until changes.length()) {
                    val change = changes.getJSONObject(i)
                    events.put(change)
                    if (change.optString("value").contains("chunk 0 ")) sawText = true
                    if (change.optJSONObject("value")?.optString("resultJson") == """{"ok":true}""") sawTool = true
                }
            }
            if (events.length() > 0) result.put("changes", events)
            println(result)
        }
    }
    check(sawText && sawTool)
    val core = MemohClient()
    core.close()
    core.close()
    check(runCatching { core.dispatch("{}") }.isFailure)
}
