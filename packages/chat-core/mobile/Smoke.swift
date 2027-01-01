import Foundation

/** This executable deliberately rejects external origins and uses an ephemeral cookie jar. */
@main
enum Smoke {
    enum Check: Error { case mismatch(String), unavailable }

    actor Updates {
        var sawText = false
        var sawAppend = false
        var sawState = false
        var sawReload = false
        var admitted = false
        private var packets = [Data]()

        func read(_ bytes: Data) {
            packets.append(bytes)
            let value = String(decoding: bytes, as: UTF8.self)
            if value.contains("chunk 0 ") { sawText = true }
            if let packet = try? JSONSerialization.jsonObject(with: bytes) as? [String: Any],
               let changes = packet["changes"] as? [[String: Any]] {
                if let slots = packet["textSlots"] as? [Int], !slots.isEmpty,
                   slots == changes.compactMap({ $0["slot"] as? Int }) { sawAppend = true }
                for change in changes where change["kind"] as? String == "state" {
                    guard let state = change["value"] as? [String: Any] else { continue }
                    if state["initialized"] as? Bool == true, state["turnOpen"] as? Bool == false,
                       state["phase"] as? String == "" { sawState = true }
                }
            }
            if value.contains("Refreshed while observing") { sawReload = true }
            if value.contains(#""admitted":true"#) { admitted = true }
        }

        func drain() -> [Data] {
            defer { packets.removeAll(keepingCapacity: true) }
            return packets
        }
    }

    /** The integration fixture persists only a marker. Never write a credential to this file. */
    struct Marker: MemohRecoveryStore {
        private func entry(_ key: String) -> URL {
            url.appendingPathExtension(key == "hint" ? "hint" : "chat")
        }
        func read(_ key: String, for origin: URL) throws -> Data? {
            try? Data(contentsOf: entry(key))
        }
        func write(_ value: Data?, key: String, for origin: URL) throws {
            if fault == "checkpoint", key != "hint", value == nil { throw Check.unavailable }
            if let value { try value.write(to: entry(key), options: .atomic) }
            else { try? FileManager.default.removeItem(at: entry(key)) }
        }
        func erase(for origin: URL) throws {
            try write(nil, key: "hint", for: origin)
            try write(nil, key: "page", for: origin)
        }
        let url: URL
        var fault = ""
        func load(for origin: URL) -> [HTTPCookie] {
            guard (try? String(contentsOf: url, encoding: .utf8)) == "present" else { return [] }
            return HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": "memoh_sid=local; Path=/; HttpOnly; Max-Age=3600"], for: origin)
        }
        func save(_ cookies: [HTTPCookie], for origin: URL) throws {
            if fault == "cookie" || (fault == "clear" && cookies.isEmpty) { throw Check.unavailable }
            if cookies.contains(where: { $0.name != "memoh_sid" }) {
                try? "unexpected".write(to: url, atomically: true, encoding: .utf8)
                return
            }
            if (try? String(contentsOf: url, encoding: .utf8)) == "unexpected" { return }
            let marker = cookies.contains { $0.name == "memoh_sid" } ? "present" : "empty"
            try? marker.write(to: url, atomically: true, encoding: .utf8)
        }
    }

    /** The fixture holds every Observe open after its first change. Wait for all six
     * before GetMe so it cannot win the last HTTP/1.1 connection by racing startup. */
    static func checkCapacity(_ client: MemohClient, identity: MemohClient.Identity) async throws {
        var pages = [(MemohClient, UInt32)]()
        for _ in 0..<6 {
            let page = try await client.fork(identity)
            let opened = try await page.open(scope: 0, conversationId: UUID())
            guard let scope = (try JSONSerialization.jsonObject(with: opened) as? [String: Any])?["scope"] as? UInt32
            else { throw Check.mismatch("no page scope") }
            pages.append((page, scope))
        }
        let count = pages.count
        try await withThrowingTaskGroup(of: Void.self) { group in
            defer { group.cancelAll() }
            let (updates, ready) = AsyncStream<Int>.makeStream()
            for (index, (page, scope)) in pages.enumerated() {
                group.addTask {
                    _ = try await page.perform(Data(#"{"op":"observe","scope":\#(scope)}"#.utf8)) { data in
                        if let update = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                           let changes = update["changes"] as? [Any], !changes.isEmpty {
                            ready.yield(index)
                        }
                    }
                    throw Check.mismatch("observation ended early")
                }
            }
            group.addTask {
                var seen = Set<Int>()
                for await index in updates {
                    seen.insert(index)
                    if seen.count == count {
                        let me = try await client.execute(.me(scope: identity.scope))
                        guard me.user?.id == identity.userId else { throw Check.mismatch("wrong account") }
                        return
                    }
                }
                throw CancellationError()
            }
            group.addTask {
                try await Task.sleep(nanoseconds: 2_500_000_000)
                throw Check.mismatch("timed out waiting for six observations and GetMe")
            }
            try await group.next()
        }
    }

    /** The first state proves that the temporary Observe is live. Exercise both a listener
     * started during open and one started immediately after a real checkpoint recovery. */
    static func checkHandoff(_ client: MemohClient, identity: MemohClient.Identity,
                             page: MemohClient, id: UUID, restore: Bool) async throws {
        var seed: UInt32 = 0
        if restore {
            let saved = try await page.open(scope: 0, conversationId: id)
            guard let scope = (try JSONSerialization.jsonObject(with: saved) as? [String: Any])?["scope"] as? UInt32
            else { throw Check.mismatch("seed scope") }
            _ = try await page.execute(.draft(scope: scope, text: "saved"))
            try await page.saveCheckpoint(scope: scope)
            seed = scope
        }
        let initial = seed
        let (states, ready) = AsyncStream<UInt32>.makeStream()
        let attached: @Sendable (Data) async -> Void = { bytes in
            if let input = try? JSONSerialization.jsonObject(with: bytes) as? [String: Any],
               input["changes"] != nil, let scope = input["scope"] as? UInt32 { ready.yield(scope) }
        }
        let opening = Task {
            defer { ready.finish() }
            if restore { return try await page.reopen(scope: initial, conversationId: id, onUpdate: attached) }
            return try await page.open(scope: initial, conversationId: id, onUpdate: attached)
        }
        defer { opening.cancel() }
        var iterator = states.makeAsyncIterator()
        guard let scope = await iterator.next() else { throw Check.mismatch("no attached state") }
        let (remote, delivered) = AsyncStream<Void>.makeStream()
        func follow() -> Task<Void, Error> {
            Task {
                defer { delivered.finish() }
                try await page.follow(scope: scope) { bytes in
                    if let event = try? JSONSerialization.jsonObject(with: bytes) as? [String: Any],
                       event["scope"] as? UInt32 == scope, let changes = event["changes"] as? [[String: Any]],
                       let value = changes.first?["value"] as? [String: Any], value["turnClock"] as? String == "3" {
                        delivered.yield()
                    }
                }
            }
        }
        let early = restore ? nil : follow()
        _ = try await client.execute(.me(scope: identity.scope))
        let opened = try await opening.value
        guard (try JSONSerialization.jsonObject(with: opened) as? [String: Any])?["scope"] as? UInt32 == scope
        else { throw Check.mismatch("changed page") }
        let listener = early ?? follow()
        defer { listener.cancel() }
        var next = remote.makeAsyncIterator()
        guard await next.next() != nil else { throw Check.mismatch("page observation ended early") }
        let view = try await page.view(scope: scope)
        guard view.live == nil, view.state?.turnClock == "3", !restore || view.draft == "saved"
        else { throw Check.mismatch("lost remote state or draft") }
        listener.cancel()
        _ = await listener.result
    }

    static func main() async throws {
        guard let url = URL(string: CommandLine.arguments[1]), url.host == "127.0.0.1" else {
            throw Check.mismatch("local origin required")
        }
        if CommandLine.arguments.count == 4, CommandLine.arguments[2] == "--retired" {
            let store = Marker(url: URL(fileURLWithPath: CommandLine.arguments[3]), fault: "clear")
            let client = try MemohClient(origin: url, credentials: store)
            try store.write(Data("saved".utf8), key: "page", for: url)
            do {
                _ = try await client.perform(Data(#"{"op":"invalidate"}"#.utf8))
                throw Check.mismatch("missing storage error")
            } catch MemohClient.Failure.storageUnavailable {}
            guard try store.read("page", for: url) == nil else { throw Check.mismatch("incomplete recovery cleanup") }
            return
        }
        if CommandLine.arguments.count == 4, CommandLine.arguments[2].hasPrefix("--store-") {
            let mode = String(CommandLine.arguments[2].dropFirst("--store-".count))
            let fault = switch mode {
            case "delete", "denied", "saved": ""
            case "login", "cookie": "cookie"
            case "checkpoint": "checkpoint"
            default: "clear"
            }
            let store = Marker(url: URL(fileURLWithPath: CommandLine.arguments[3]), fault: fault)
            let client = try MemohClient(origin: url, credentials: store)
            _ = try await client.perform(Data(#"{"op":"protocol","streamService":true}"#.utf8))
            let restored: UInt32? = mode == "login" ? 0 : try await client.restoreSession(scope: 0).scope
            guard let scope = restored else { throw Check.mismatch("missing scope") }
            let identity = mode.hasPrefix("expired") ? try await client.identity(scope: scope) : nil
            let page: MemohClient? = if let identity { try await client.fork(identity) } else { nil }
            try store.write(Data("tenant".utf8), key: "hint", for: url)
            try store.write(Data("saved".utf8), key: "page", for: url)
            let command: MemohCommand
            switch mode {
            case "login": command = try .login(scope: scope, email: "local@example.invalid", password: "fixture")
            case "cookie", "saved", "expired", "expired-cookie": command = try .devices(scope: scope)
            case "checkpoint": command = try .deleteSession(scope: scope, conversationId: "00000000-0000-4000-8000-000000000001")
            case "logout", "ok-logout", "failed-logout": command = try .logout(scope: scope)
            default: command = try .deleteAccount(scope: scope)
            }
            do {
                let reply = try await client.execute(command)
                if mode != "saved" {
                    guard mode == "delete", let next = reply.scope, next != scope else { throw Check.mismatch(mode) }
                }
            } catch MemohClient.Failure.rejected(_, 403, _) where mode == "denied" {
            } catch MemohClient.Failure.storageUnavailable where !["denied", "delete", "saved"].contains(mode) {}
            if let page, let identity {
                do {
                    _ = try await page.identity(scope: 0)
                    throw Check.mismatch("expired page still active")
                } catch is CancellationError {}
                do {
                    _ = try await client.fork(identity)
                    throw Check.mismatch("expired identity still active")
                } catch is CancellationError {}
                guard try store.read("hint", for: url) == nil else { throw Check.mismatch("stale hint") }
            }
            if ["login", "cookie", "saved", "expired-cookie"].contains(mode) {
                _ = try await client.execute(.site(scope: scope))
            }
            let erased = try store.read("page", for: url) == nil
            guard erased == (["delete", "locked"].contains(mode) || mode.hasSuffix("logout")) else { throw Check.mismatch("draft " + mode) }
            return
        }
        let store = CommandLine.arguments.count == 4 ? Marker(url: URL(fileURLWithPath: CommandLine.arguments[3])) : nil
        let client = try MemohClient(origin: url, credentials: store, language: "zh-CN") { challenge in
            guard challenge.action == "otp", let key = challenge.providers.first, key.siteKey == "fixture"
            else { throw Check.mismatch("bad challenge") }
            return .init(provider: key.provider, token: "proof-" + key.provider)
        }
        let updates = Updates()
        let replay = CommandLine.arguments.contains("--replay")
        let jsonLines = replay || CommandLine.arguments.contains("--jsonl")
        var scope: UInt32 = 0
        func call(_ action: String, _ match: String) async throws {
            var input = try JSONSerialization.jsonObject(with: Data(action.utf8)) as? [String: Any] ?? [:]
            input["scope"] = scope
            let data = try await client.perform(JSONSerialization.data(withJSONObject: input)) { data in await updates.read(data) }
            let packets = await updates.drain()
            guard var reply = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw Check.mismatch("invalid reply")
            }
            if let next = reply["scope"] as? UInt32 { scope = next }
            let result = String(decoding: data, as: UTF8.self)
            guard result.contains(match) else { throw Check.mismatch(match) }
            if jsonLines {
                var events = [Any]()
                for packet in packets {
                    let update = try JSONSerialization.jsonObject(with: packet) as? [String: Any]
                    if let changes = update?["changes"] as? [Any] { events.append(contentsOf: changes) }
                }
                if !events.isEmpty { reply["changes"] = events }
                let record: [String: Any] = replay ? ["action": action, "expected": match, "result": reply] : reply
                print(String(decoding: try JSONSerialization.data(withJSONObject: record), as: UTF8.self))
            }
        }
        if CommandLine.arguments.contains("--stepup") {
            let login = try await client.restoreSession(scope: 0)
            guard let active = login.scope else { throw Check.mismatch("missing session") }
            for index in 0..<5 {
                _ = try await client.execute(.changePassword(scope: active, newPassword: "synthetic-new-value")) { step in
                    switch (index, step.methods ?? []) {
                    case (0, ["totp"]): return .totp("123456")
                    case (1, ["password", "email_otp"]): return .password("synthetic-password")
                    case (2, ["password", "email_otp"]): return .requestEmail
                    case (2, ["email_otp"]), (3, ["email_otp"]):
                        guard step.challengeId != nil else { throw Check.mismatch("missing email challenge") }
                        return .otp("654321")
                    case (4, ["passkey"]): return .passkey { _ in "{}" }
                    default: throw Check.mismatch("unexpected verification method")
                    }
                }
            }
            return
        }
        if CommandLine.arguments.contains("--authfaults") {
            _ = try MemohClient(origin: URL(string: "HTTP://LOCALHOST:8000")!)
            _ = try await client.execute(.site(scope: 0))
            let email = "test@example.invalid"
            let otp = try await client.execute(.sendCode(scope: 0, email: email))
            let mfa = try await client.execute(.verifyCode(scope: 0, email: email, challengeId: otp.challengeId, code: "123456"))
            guard mfa.mfaTicket == "fixture" && mfa.kind == "mfa" else { throw Check.mismatch("MFA challenge") }
            do {
                try await call(#"{"op":"verifyMfa","mfaTicket":"fixture","totpCode":"bad"}"#, "never")
                throw Check.mismatch("accepted invalid code")
            } catch MemohClient.Failure.rejected("iam.mfa_invalid", 401, _) {}
            let login = try await client.execute(.verifyMfa(scope: 0, mfaTicket: mfa.mfaTicket, totpCode: "654321"))
            guard let signedIn = login.scope, login.user?.id == "u", login.kind == "authenticated",
                  login.tenants?.first?.tenant?.id == login.activeTenantId else { throw Check.mismatch("login") }
            scope = signedIn
            let page = try await client.fork(client.identity(scope: scope))
            do {
                try await call(#"{"op":"changePassword"}"#, "never")
                throw Check.mismatch("accepted invalid credentials")
            } catch MemohClient.Failure.rejected("iam.invalid_credentials", 401, _) {}
            try await call(#"{"op":"me"}"#, "user")
            guard try await page.identity(scope: 0).userId == "u" else { throw Check.mismatch("lost lease") }
            _ = try await client.execute(.revokeDevice(scope: scope, sessionId: "device")) { challenge in
                guard challenge.methods == ["passkey"] else { throw Check.mismatch("step up") }
                return .passkey { options in
                    guard options == #"{"challenge":"local"}"# else { throw Check.mismatch("passkey options") }
                    return #"{"id":"local"}"#
                }
            }
            let list = try await client.execute(.directory(scope: scope))
            guard list.directory?.items.first?.title == "Synthetic", list.directory?.pollMs == 15000
            else { throw Check.mismatch("directory") }
            do {
                try await call(#"{"op":"devices"}"#, "never")
                throw Check.mismatch("accepted expired session")
            } catch MemohClient.Failure.rejected("signed_out", _, _) {}
            do {
                _ = try await page.identity(scope: 0)
                throw Check.mismatch("retained stale lease")
            } catch is CancellationError {}
            return
        }
        if let mode = CommandLine.arguments.dropFirst(2).first,
           ["--denied", "--missing", "--overlap", "--background", "--join", "--handoff", "--reopen", "--external"].contains(mode) {
            if mode == "--background" || mode == "--external" {
                try await call(#"{"op":"protocol","streamService":true}"#, "true")
            }
            try await call(#"{"op":"me"}"#, "authenticated")
            let identity = try await client.identity(scope: scope)
            let page = try await client.fork(identity)
            let id = UUID(uuidString: "00000000-0000-4000-8000-000000000001")!
            if mode == "--handoff" || mode == "--reopen" {
                try await checkHandoff(client, identity: identity, page: page, id: id, restore: mode == "--reopen")
                return
            }
            if mode == "--join" {
                let watch = Task {
                    try await page.open(scope: 0, conversationId: id) { data in await updates.read(data) }
                }
                defer { watch.cancel() }
                var receipt: UInt32?
                while receipt == nil {
                    try await Task.sleep(nanoseconds: 10_000_000)
                    if let snapshot = await updates.drain().first {
                        receipt = (try JSONSerialization.jsonObject(with: snapshot) as? [String: Any])?["scope"] as? UInt32
                    }
                }
                guard let receipt else { throw Check.mismatch("missing scope") }
                for _ in 0..<2 {
                    let message = UUID()
                    let notices = Updates()
                    _ = try await page.send(scope: receipt, messageId: message, text: "append") { data in await notices.read(data) }
                    let packets = try await notices.drain().compactMap { try JSONSerialization.jsonObject(with: $0) as? [String: Any] }
                    let admitted = packets.filter { $0["admitted"] as? Bool == true }
                    guard admitted.count == 1, admitted.first?["messageId"] as? String == message.uuidString.lowercased(),
                          try await page.view(scope: receipt).live?.messageId == "00000000-0000-4000-8000-000000000005"
                    else { throw Check.mismatch("lost append receipt") }
                }
                return
            }
            if mode == "--denied" || mode == "--missing" {
                do {
                    _ = try await page.open(scope: 0, conversationId: id) { bytes in await updates.read(bytes) }
                    throw Check.mismatch("expected revoked access")
                } catch is CancellationError {}
                let packets = await updates.drain()
                let revoked = try packets.compactMap { try JSONSerialization.jsonObject(with: $0) as? [String: Any] }
                    .filter { $0["revoked"] as? Bool == true }
                guard revoked.count == 1, revoked[0]["status"] as? Int == (mode == "--denied" ? 403 : 404)
                else { throw Check.mismatch("missing revocation") }
                return
            }
            let opened = try await page.open(scope: 0, conversationId: id)
            guard let receipt = (try JSONSerialization.jsonObject(with: opened) as? [String: Any])?["scope"] as? UInt32
            else { throw Check.mismatch("no page scope") }
            if mode == "--external" {
                let rows = try await page.transcript(scope: receipt).items
                guard rows.count == 4, rows.prefix(3).allSatisfy({
                    $0.source == "history" && $0.event == "externalEvent" && $0.kind == "externalEvent" &&
                        $0.text == nil && $0.user == nil
                }), let event = rows[0].externalEvent, let file = event.attachments?.first,
                    event.source == "execution", event.eventId == "exec_same", event.text == "inspect",
                    file.kind == "file", file.name == "log.txt", file.mimeType == "text/plain",
                    file.storageKey == "logs/1", file.sizeBytes == "9007199254740993",
                    let image = rows[1].externalEvent, image.text == nil,
                    image.attachments?.first?.url == "data:image/png;base64,iVBORw0KGgo=",
                    let old = rows[2].externalEvent, old.text == "legacy", old.attachments == nil,
                    rows[3].text == "answer", rows[3].externalEvent == nil
                else { throw Check.mismatch("external event history") }
                return
            }
            let timeline = try await page.transcript(scope: receipt, limit: 2)
            guard timeline.start + timeline.items.count == timeline.total,
                  timeline.items.first?.kind == "reply", timeline.items.first?.pos?.commitIndex != nil,
                  mode == "--background" || timeline.items.last?.kind == "outcome"
            else { throw Check.mismatch("typed transcript") }
            let saved = try await page.view(scope: receipt)
            guard saved.loaded, saved.state?.turnClock == "9007199254740993", !saved.reading,
                  saved.nextBefore?.commitIndex == (mode == "--background" ? "9007199254750961" : "9007199254750972")
            else { throw Check.mismatch("unusable history cursor") }
            if mode == "--background" {
                guard saved.pendingAsks.first?.askId == "9007199254740994",
                      saved.pendingAsks.first?.questions?.first?.isSecret == true
                else { throw Check.mismatch("lost question") }
                let other = "00000000-0000-4000-8000-000000000007"
                let admin = try await client.fork(identity, managementTenant: other)
                let deletion = try await admin.perform(Data(#"{"op":"deleteSession","scope":0,"conversationId":"00000000-0000-4000-8000-000000000001"}"#.utf8))
                guard String(decoding: deletion, as: UTF8.self).contains(other),
                      try await page.view(scope: receipt).canSend else { throw Check.mismatch("wrong deletion target") }
                return
            }
            async let observe = page.perform(Data(#"{"op":"observe","scope":\#(receipt)}"#.utf8))
            _ = try await page.perform(Data(#"{"op":"history","scope":\#(receipt)}"#.utf8))
            let value = try await JSONSerialization.jsonObject(with: observe) as? [String: Any]
            guard value?["ended"] as? Bool == true, value?["coalesced"] as? Bool == true
            else { throw Check.mismatch("observer waited for EOF") }
            return
        }
        if CommandLine.arguments.contains("--capacity") {
            try await call(#"{"op":"me"}"#, "authenticated")
            try await checkCapacity(client, identity: client.identity(scope: scope))
            return
        }
        if CommandLine.arguments.contains("--switch") {
            try await call(#"{"op":"me"}"#, "authenticated")
            let identity = try await client.identity(scope: scope)
            let page = try await client.fork(identity)
            let opened = try await page.open(scope: 0, conversationId: UUID(uuidString: "00000000-0000-4000-8000-000000000001")!)
            guard let receipt = (try JSONSerialization.jsonObject(with: opened) as? [String: Any])?["scope"] as? UInt32
            else { throw Check.mismatch("no page scope") }
            let observation = Task { try await page.follow(scope: receipt) { _ in } }
            try await call(#"{"op":"me"}"#, "Fixture")
            try await call(#"{"op":"selectTenant","tenantId":"00000000-0000-4000-8000-000000000007"}"#, "00000000-0000-4000-8000-000000000007")
            do { try await observation.value; throw Check.mismatch("observation survived tenant change") }
            catch is CancellationError {}
            do { _ = try await page.view(scope: receipt); throw Check.mismatch("previous tenant visible") }
            catch is CancellationError {}
            return
        }
        if CommandLine.arguments.contains("--race") {
            try await call(#"{"op":"me"}"#, "authenticated")
            let image = Data(repeating: 0xfa, count: 1024 * 1024).base64EncodedString()
            try await call(#"{"op":"uploadAvatar","contentType":"image/png","imageData":"\#(image)"}"#, "user")
            let identity = try await client.identity(scope: scope)
            let page = try await client.fork(identity)
            let sibling = try await client.fork(identity, managementTenant: identity.tenantId)
            let opened = try await page.open(scope: 0, conversationId: UUID(uuidString: "00000000-0000-4000-8000-000000000005")!, fresh: true)
            guard let receipt = (try JSONSerialization.jsonObject(with: opened) as? [String: Any])?["scope"] as? UInt32
            else { throw Check.mismatch("no page scope") }
            guard let store else { throw Check.mismatch("no recovery store") }
            let blocked = store.url.appendingPathExtension("chat")
            try FileManager.default.createDirectory(at: blocked, withIntermediateDirectories: false)
            do {
                _ = try await page.send(scope: receipt, messageId: UUID(), text: "Hello",
                                        providerId: "00000000-0000-4000-8000-000000000003", model: "fixture")
                throw Check.mismatch("submitted despite checkpoint failure")
            } catch MemohClient.Failure.checkpointFailed {}
            let unsent = try await page.view(scope: receipt)
            guard unsent.canSend, unsent.draft == "Hello", unsent.live == nil
            else { throw Check.mismatch("lost unsent draft") }
            try FileManager.default.removeItem(at: blocked)
            let sending = Task {
                try await page.send(scope: receipt, messageId: UUID(uuidString: "00000000-0000-4000-8000-000000000006")!,
                                    text: "Hello", providerId: "00000000-0000-4000-8000-000000000003", model: "fixture") { data in
                    if String(decoding: data, as: UTF8.self).contains("chunk 0 ") {
                        guard let view = try? await page.view(scope: receipt),
                              view.live?.target?.model == "fixture", view.live?.accepted == true,
                              view.live?.slots.contains(where: { $0.text?.contains("chunk 0 ") == true }) == true,
                              view.edits.contains(where: { $0.source == "Preview" }) else { return }
                        try? await Task.sleep(nanoseconds: 800_000_000)
                    }
                    await updates.read(data)
                }
            }
            while !(await updates.admitted) { try await Task.sleep(nanoseconds: 10_000_000) }
            guard let saved = try store.read("page", for: url),
                  let checkpoint = try JSONSerialization.jsonObject(with: saved) as? [String: Any],
                  let inputs = checkpoint["inputs"] as? [[String: Any]],
                  inputs.first?["messageId"] as? String == "00000000-0000-4000-8000-000000000006",
                  inputs.first?["text"] as? String == "Hello", checkpoint["text"] as? String == ""
            else { throw Check.mismatch("missing pending receipt") }
            let follow = Task {
                try await page.follow(scope: receipt) { data in await updates.read(data) }
            }
            guard try await String(decoding: sending.value, as: UTF8.self).contains("SAVEDEND")
            else { throw Check.mismatch("missing settled reply") }
            for _ in 0..<100 {
                if await updates.sawState { break }
                try await Task.sleep(nanoseconds: 20_000_000)
            }
            let settled = try await page.view(scope: receipt)
            guard await updates.sawState, await updates.sawText, await updates.sawAppend, settled.canSend, settled.settlement == "completed",
                  try await sibling.identity(scope: 0).userId == identity.userId
            else { throw Check.mismatch("observation lost after readback") }
            try await call(#"{"op":"logout"}"#, "{}")
            do {
                try await follow.value
                throw Check.mismatch("expected cancelled follow")
            } catch is CancellationError {}
            do {
                _ = try await sibling.view(scope: 0)
                throw Check.mismatch("stale page released data")
            } catch is CancellationError {}
            return
        }
        if CommandLine.arguments.contains("--resume") {
            let auth = try await client.restoreSession(scope: 0)
            guard auth.kind == "authenticated", let active = auth.scope else { throw Check.mismatch("cold identity") }
            scope = active
            let stored = try await client.fork(client.identity(scope: scope))
            let draft = try await stored.reopen(scope: 0, conversationId: UUID(uuidString: "00000000-0000-4000-8000-000000000009")!)
            let restored = try JSONSerialization.jsonObject(with: draft) as? [String: Any]
            guard restored?["draft"] as? String == "Synthetic draft ☕ 🐾" else { throw Check.mismatch("cold editor") }
            try await call(#"{"op":"open","managed":true,"conversationId":"00000000-0000-4000-8000-000000000001"}"#, "Message 9999 |")
            let oldScope = scope
            let observation = Task {
                try await client.follow(scope: oldScope) { data in await updates.read(data) }
            }
            while !(await updates.sawState) { try await Task.sleep(nanoseconds: 10_000_000) }
            guard await updates.sawReload else { throw Check.mismatch("missing reloaded history") }
            try await call(#"{"op":"new","conversationId":"00000000-0000-4000-8000-000000000005"}"#, "turnClock")
            do {
                try await observation.value
                throw Check.mismatch("expected cancelled observation")
            } catch is CancellationError {}
            let send = Data(#"{"op":"send","scope":\#(scope),"text":"Hello","messageId":"00000000-0000-4000-8000-000000000006","providerId":"00000000-0000-4000-8000-000000000003","model":"fixture"}"#.utf8)
            let sending = Task {
                try await client.perform(send) { data in await updates.read(data) }
            }
            while !(await updates.admitted) { try await Task.sleep(nanoseconds: 10_000_000) }
            try await call(#"{"op":"follow"}"#, #""canAppend":true"#)
            try await call(#"{"op":"view"}"#, #""canSend":true"#)
            guard try await String(decoding: sending.value, as: UTF8.self).contains("SAVEDEND")
            else { throw Check.mismatch("missing settled reply") }
            try await call(#"{"op":"logout"}"#, "{}")
            return
        }
        try await call(#"{"op":"site"}"#, "email_otp")
        try await call(#"{"op":"sendCode","captcha":{"provider":"fixture","token":"synthetic","action":"send_email_otp"},"email":"sample@example.invalid"}"#, "challenge1")
        try await call(#"{"op":"verifyCode","email":"sample@example.invalid","challengeId":"challenge1","code":"123456"}"#, "signup")
        try await call(#"{"op":"pendingSignup"}"#, "requiredLegalDocuments")
        try await call(#"{"op":"completeSignup","acceptedAgreements":[{"type":"terms_of_service","version":"fixture"},{"type":"acceptable_use_policy","version":"fixture"},{"type":"privacy_policy","version":"fixture"}]}"#, "authenticated")
        if CommandLine.arguments.contains("--seed") {
            let page = try await client.fork(client.identity(scope: scope))
            let opened = try await page.open(scope: 0, conversationId: UUID(uuidString: "00000000-0000-4000-8000-000000000009")!, fresh: true)
            let data = try JSONSerialization.jsonObject(with: opened) as? [String: Any]
            guard let current = data?["scope"] as? UInt32 else { throw Check.mismatch("missing page") }
            _ = try await page.execute(.draft(scope: current, text: "Synthetic draft ☕ 🐾"))
            try await page.saveCheckpoint(scope: current)
            return
        }
        try await call(#"{"op":"logout"}"#, "{}")
        try await call(#"{"op":"sendCode","captcha":{"provider":"fixture","token":"synthetic","action":"send_email_otp"},"email":"sample@example.invalid"}"#, "challenge2")
        try await call(#"{"op":"verifyCode","email":"sample@example.invalid","challengeId":"challenge2","code":"123456"}"#, "mfa")
        try await call(#"{"op":"verifyMfa","mfaTicket":"fixture-ticket","totpCode":"654321"}"#, "authenticated")
        try await call(#"{"op":"me"}"#, "Fixture")
        try await call(#"{"op":"profile","displayName":"Updated"}"#, "Updated")
        try await call(#"{"op":"tenants"}"#, "owner")
        try await call(#"{"op":"agents"}"#, "default")
        try await call(#"{"op":"providers"}"#, "fixture")
        try await call(#"{"op":"sessions"}"#, "Synthetic")
        try await call(#"{"op":"open","conversationId":"00000000-0000-4000-8000-000000000001"}"#, "Message 9999 |")
        try await call(#"{"op":"older"}"#, "Message 9958 |")
        try await call(#"{"op":"refreshState"}"#, "Message 9958 |")
        try await call(#"{"op":"observe"}"#, "ended")
        guard await updates.sawState else { throw Check.mismatch("observed state") }
        try await call(#"{"op":"draft","text":"Unsent"}"#, "Unsent")
        try await call(#"{"op":"config","messageId":"00000000-0000-4000-8000-000000000007","providerId":"00000000-0000-4000-8000-000000000003","model":"fixture","reasoningEffort":"high"}"#, "completed")
        try await call(#"{"op":"compact","messageId":"00000000-0000-4000-8000-000000000008"}"#, "completed")
        try await call(#"{"op":"new","conversationId":"00000000-0000-4000-8000-000000000005"}"#, "turnClock")
        try await call(#"{"op":"draft","text":"Hello 🐾"}"#, "Hello 🐾")
        try await call(#"{"op":"send","messageId":"00000000-0000-4000-8000-000000000006","providerId":"00000000-0000-4000-8000-000000000003","model":"fixture"}"#, "SAVEDEND")
        guard await updates.sawText else { throw Check.mismatch("live rendering") }
        try await call(#"{"op":"sessions"}"#, "Hello 🐾")
        try await call(#"{"op":"logout"}"#, "{}")
        if !jsonLines {
            print("Swift completed account, paging, creation, replay, history and logout.")
        }
    }
}
