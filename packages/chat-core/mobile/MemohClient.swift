import Foundation
import MemohCore
import os

/** The host owns protected storage keyed by the exact server origin and account container.
 * Replace the full set on save. An empty set means erase the previous credentials. */
public protocol MemohCredentialStore: Sendable {
    func load(for origin: URL) throws -> [HTTPCookie]
    func save(_ cookies: [HTTPCookie], for origin: URL) throws
}

/** Explicit logout and confirmed account deletion erase the entire recovery slot. */
public protocol MemohRecoveryStore: MemohCredentialStore {
    func read(_ key: String, for origin: URL) throws -> Data?
    func write(_ value: Data?, key: String, for origin: URL) throws
    func erase(for origin: URL) throws
}

/** One client per server and credential container. The actor serializes native calls across awaits. */
public actor MemohClient {
    public enum Failure: Error {
        case storageUnavailable
        /** The pending input could not be persisted. Its submit request never started. */
        case checkpointFailed
        case invalidOrigin
        case invalidResult
        case rejected(String, Int?, Data)
    }

    /** A stream retains its page handle until removal. The transport gate serializes
     * all native calls, including liveness checks from a different page actor. */
    private final class Handle: @unchecked Sendable {
        let pointer: OpaquePointer?
        init(_ pointer: OpaquePointer? = memoh_client_new()) { self.pointer = pointer }
        deinit { memoh_client_free(pointer) }
    }

    private struct Request: Decodable {
        let id: UInt32
        let path: String
        let headers: [String: String]
        let bodyBase64: Data
        let delayMs: UInt64
    }

    private struct Result: Decodable {
        let request: Request?
        let error: String?
        let status: Int?
        let ended: Bool?
        let admitted: Bool?
    }

    private enum Packet: Sendable {
        case response(HTTPURLResponse)
        case chunk(Data)
    }

    public struct CaptchaChallenge: Decodable, Sendable {
        public struct Provider: Decodable, Sendable {
            public let provider: String
            public let siteKey, scriptOrigin: String?
        }
        public let action: String
        public let providers: [Provider]
    }

    public struct CaptchaProof: Sendable {
        public let provider, token: String
        public init(provider: String, token: String) {
            self.provider = provider
            self.token = token
        }
    }
    public typealias CaptchaSolver = @Sendable (CaptchaChallenge) async throws -> CaptchaProof

    public struct Identity: Codable, Sendable {
        public let scope: UInt32
        public let userId: String
        public let tenantId: String
    }

    /** A stable display slice. The core has already replaced provisional tools and
     * removed echoed inputs. Position is absent on uncommitted rows. */
    public struct HistoryItem: Decodable, Sendable {
        public struct Tool: Decodable, Sendable {
            public let instanceId, name, title, argumentsJson, resultJson, timeoutAt: String?
            public let isError: Bool?
        }
        public struct Work: Decodable, Sendable {
            public let first, last: View.Position?
            public let toolCount, progressCount, reasoningCount: String?
        }
        public struct ExternalEvent: Decodable, Sendable {
            public let source, eventId, text: String?
            public let attachments: [View.State.Input.Attachment]?
        }
        public let key, source, kind: String
        public let pos: View.Position?
        public let text, outcome, event: String?
        public let hasNotice: Bool?
        public let tool: Tool?
        public let user: View.State.Input?
        public let externalEvent: ExternalEvent?
        public let work: Work?
    }

    public struct Transcript: Decodable, Sendable {
        public let scope, window: UInt32
        public let start, total: Int
        public let items: [HistoryItem]
    }

    public struct Reply: Decodable, Sendable {
        public struct User: Decodable, Sendable {
            public let id, displayName, email, handle, avatarUrl, locale: String?
        }
        public struct Tenant: Decodable, Sendable {
            public let id, displayName, slug: String?
            public let suspended: Bool?
        }
        public struct Membership: Decodable, Sendable {
            public struct Member: Decodable, Sendable { public let role: String? }
            public let tenant: Tenant?
            public let member: Member?
        }
        public struct Document: Decodable, Sendable {
            public let type, version, url: String?
        }
        public struct Capabilities: Decodable, Sendable {
            public let authMethods: [String]?
            public let requiredLegalDocuments: [Document]?
        }
        public struct Signup: Decodable, Sendable {
            public let email, authMethod, suggestedDisplayName, suggestedTenantName, locale, expiresAt: String?
            public let requiredLegalDocuments: [Document]?
        }
        public struct Conversation: Codable, Sendable {
            public let id, title, turnClock, archivedAt: String?
            public let turnOpen, waiting, hasPendingAsk: Bool?
            public let created_at, updated_at: String?
        }
        public struct Directory: Decodable, Sendable {
            public let items: [Conversation]
            public let next_cursor, prev_cursor: String?
            public let pollMs: Int?
            public let removedPins, failedIds: [String]?
        }
        public struct Model: Codable, Sendable {
            public struct Effort: Codable, Sendable {
                public let supportedLevels: [String]?
                public let defaultLevel: String?
            }
            public let providerId, providerName, slug, name: String
            public let contextWindow, maxOutputTokens: String?
            public let supportsTools, supportsVision, supportsReasoning: Bool?
            public let effort: Effort?
            public let serviceTiers: [String]?
        }
        public struct Item: Decodable, Sendable {
            public let id, name, display_name, userAgentSummary, ipMasked, lastSeenAt, expiresAt: String?
            public let isCurrent: Bool?
        }
        public fileprivate(set) var raw: Data? = nil
        public let scope: UInt32?
        public let path: String?
        public let kind, challengeId, optionsJson, authorizeUrl, mfaTicket, stepUpExpiresAt: String?
        public let activeTenantId, tenantId, conversationId, currentSessionId: String?
        public let methods, mfaMethods: [String]?
        public let capabilities: Capabilities?
        public let pendingSignup: Signup?
        public let user: User?
        public let tenants, memberships: [Membership]?
        public let directory: Directory?
        public let models: [Model]?
        public let items: [Item]?
    }

    public struct View: Decodable, Sendable {
        public struct Edit: Decodable, Sendable {
            public let source: String
            public let index: Int
            public let replace: Int?
        }
        /** ProtoJSON omits default values. Keep all 64-bit fields in their wire spelling. */
        public struct Position: Decodable, Sendable {
            public let commitIndex: String?
            public let partIndex: Int?
        }
        public struct Settings: Decodable, Sendable {
            public let providerId, `protocol`, model, reasoningEffort, thinkingBudgetTokens: String?
            public let serviceTier, workspaceId, workingDirectory: String?
        }
        public struct State: Decodable, Sendable {
            public struct Input: Decodable, Sendable {
                public struct Attachment: Decodable, Sendable {
                    public let kind, mimeType, name, url, sizeBytes, storageKey: String?
                }
                public let messageId, text: String?
                public let attachments: [Attachment]?
            }
            public struct Tool: Decodable, Sendable {
                public let instanceId, name, title: String?
                public let isError: Bool?
            }
            public struct Usage: Decodable, Sendable {
                public let providerId, `protocol`, model, inputTokens, outputTokens, cachedTokens: String?
                public let cacheCreationTokens, reasoningTokens, totalTokens, contextWindowTokens: String?
                public let durationMs, ttftMs: String?
                public let retries: Int?
            }
            public let conversationId, revertClock, headCommitIndex, turnClock: String?
            public let stage, phase, activeMessageId, errorCode, outcome, resumeReason, failureNotice: String?
            public let initialized, turnOpen, canAppend: Bool?
            public let settings: Settings?
            public let latestUsage: Usage?
            public let pending: [Input]?
            public let pendingTools: [Tool]?
        }
        public struct PendingAsk: Decodable, Sendable {
            public struct Question: Decodable, Sendable {
                public struct Option: Decodable, Sendable {
                    public let label, description: String?
                }
                public let id, header, question: String?
                public let options: [Option]?
                public let isMultiSelect, isSecret: Bool?
            }
            public let askId: String?
            public let questions: [Question]?
        }
        public struct Live: Decodable, Sendable {
            public struct Slot: Decodable, Sendable {
                public struct Tool: Decodable, Sendable {
                    public let instanceId: String
                    public let name: String
                    public let title: String?
                    public let argumentsJson: String
                    public let resultJson: String
                    public let isError: Bool
                    public let timeoutAt: String?
                }
                public let key: String
                public let text: String?
                public let tool: Tool?
                public let commit: String?
            }
            public let messageId: String
            public let phase: String
            public let accepted: Bool
            public let slots: [Slot]
            public let through: String
            public let configuring: Bool
            public let failureNotice, text: String?
            public let target: Settings?
        }
        public let scope: UInt32
        public let canSend: Bool
        public let canStop: Bool
        public let confirmSettings: Bool
        public let missing: Bool
        public let draft: String
        public let live: Live?
        public let edits: [Edit]
        public let state: State?
        public let pendingAsks: [PendingAsk]
        public let nextBefore: Position?
        public let recordedMessageIds: [String]
        public let recoverable, settlement, retired: String?
        public let appending, stopping, reading, older, failed, loaded, fresh: Bool
        public let window: UInt32
    }

    /** Long-lived HTTP/1.1 streams must leave a separate pool for unary calls.
     * Both sessions retain the delegate, so the last page owns their teardown. */
    private final class Transport: Sendable {
        let gate = NSRecursiveLock()
        let delegate = Streams()
        private let unary: URLSession
        private let streams: URLSession

        /** Pages share a revocable grant. Its absence selects cookie authentication only at creation. */
        let bearer: OSAllocatedUnfairLock<String?>?
        let bearerTokenId: String?
        var retired: Bool { bearer?.withLock { $0 == nil } == true }

        init(bearerToken: String?, bearerTokenId: String?) {
            bearer = bearerToken.map { OSAllocatedUnfairLock<String?>(initialState: $0) }
            self.bearerTokenId = bearerTokenId
            let config = URLSessionConfiguration.ephemeral
            config.urlCache = nil
            config.httpShouldSetCookies = false
            config.httpCookieStorage = nil
            config.urlCredentialStorage = nil
            unary = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
            config.httpMaximumConnectionsPerHost = 64
            streams = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
        }

        func dataTask(with request: URLRequest) -> URLSessionDataTask {
            let method = request.url?.lastPathComponent
            guard method == "WatchTurn" || method == "Observe" else { return unary.dataTask(with: request) }
            var request = request
            request.timeoutInterval = 86400
            return streams.dataTask(with: request)
        }

        deinit {
            unary.invalidateAndCancel()
            streams.invalidateAndCancel()
        }
    }

    /** Delegate callbacks and actor consumers synchronize the per-task queue through one
     * lock. Suspend at the high-water mark and resume only after the consumer catches up. */
    private final class Streams: NSObject, URLSessionDataDelegate, @unchecked Sendable {
        private struct Sink {
            let task: URLSessionDataTask
            let owner: Handle
            let requestID: UInt32
            let writer: AsyncThrowingStream<Packet, Error>.Continuation
            var bytes = 0
            var chunks = 0
            var paused = false
        }
        private let lock = NSLock()
        /** taskIdentifier is only unique within a session. Each sink retains its task until removal. */
        private var sinks = [ObjectIdentifier: Sink]()

        func register(_ task: URLSessionDataTask, owner: Handle, id: UInt32) -> AsyncThrowingStream<Packet, Error> {
            let (stream, writer) = AsyncThrowingStream<Packet, Error>.makeStream()
            lock.withLock {
                sinks[ObjectIdentifier(task)] = Sink(task: task, owner: owner, requestID: id, writer: writer)
            }
            return stream
        }

        func close(_ task: URLSessionTask, error: Error? = nil) {
            let sink = lock.withLock { sinks.removeValue(forKey: ObjectIdentifier(task)) }
            sink?.writer.finish(throwing: error)
        }

        /** Never call into Rust or cancel a URLSession task under the delegate lock. */
        func cancel(where stale: (Handle, UInt32) throws -> Bool) rethrows {
            let pending = lock.withLock { Array(sinks.values) }
            for sink in pending where try stale(sink.owner, sink.requestID) { sink.task.cancel() }
        }

        func cancelAll() { cancel { _, _ in true } }

        func consumed(_ task: URLSessionTask, bytes: Int) {
            lock.withLock {
                let id = ObjectIdentifier(task)
                guard var sink = sinks[id] else { return }
                sink.bytes -= bytes
                sink.chunks -= 1
                if sink.paused && sink.bytes <= 262144 && sink.chunks <= 16 {
                    sink.paused = false
                    task.resume()
                }
                sinks[id] = sink
            }
        }

        func urlSession(_ session: URLSession, task: URLSessionTask,
                        willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                        completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
            completionHandler(nil)
        }

        func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse,
                        completionHandler: @escaping @Sendable (URLSession.ResponseDisposition) -> Void) {
            guard let http = response as? HTTPURLResponse,
                  let writer = lock.withLock({ sinks[ObjectIdentifier(dataTask)]?.writer }) else {
                close(dataTask, error: Failure.invalidResult)
                completionHandler(.cancel)
                return
            }
            writer.yield(.response(http))
            completionHandler(.allow)
        }

        func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
            lock.withLock {
                let id = ObjectIdentifier(dataTask)
                guard var sink = sinks[id] else { return }
                sink.bytes += data.count
                sink.chunks += 1
                if !sink.paused && (sink.bytes >= 1048576 || sink.chunks >= 64) {
                    dataTask.suspend()
                    sink.paused = true
                }
                sinks[id] = sink
                sink.writer.yield(.chunk(data))
            }
        }

        func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
            close(task, error: error)
        }
    }

    private let transport: Transport
    private let handle: Handle
    private let parent: MemohClient?
    private let origin: URL
    private let credentials: (any MemohCredentialStore)?
    private let cookies: HTTPCookieStorage

    private let language: String
    private let solveCaptcha: CaptchaSolver?

    public init(origin input: URL, credentials: (any MemohCredentialStore)? = nil,
                language: String = Locale.preferredLanguages.first ?? "en", solveCaptcha: CaptchaSolver? = nil,
                bearerToken: String? = nil, bearerTokenId: String? = nil) throws {
        guard var components = URLComponents(url: input, resolvingAgainstBaseURL: false),
              let host = components.host, !host.isEmpty else { throw Failure.invalidOrigin }
        components.host = host.lowercased()
        components.scheme = components.scheme?.lowercased()
        guard let origin = components.url, origin.host != nil, origin.user == nil, origin.password == nil,
              origin.query == nil, origin.fragment == nil, (1...65535).contains(origin.port ?? 443),
              components.percentEncodedPath.isEmpty || components.percentEncodedPath == "/"
        else { throw Failure.invalidOrigin }
        if origin.scheme != "https" {
            #if DEBUG
            guard origin.scheme == "http", ["127.0.0.1", "localhost", "[::1]", "::1"].contains(origin.host ?? "")
            else { throw Failure.invalidOrigin }
            #else
            throw Failure.invalidOrigin
            #endif
        }
        if let bearerTokenId {
            guard bearerToken != nil, !bearerTokenId.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            else { throw Failure.invalidResult }
        }
        if let bearerToken {
            guard bearerToken.utf8.count <= 4096,
                  bearerToken.range(of: #"\A[A-Za-z0-9._~+/-]+=*\z"#, options: .regularExpression) != nil
            else { throw Failure.invalidResult }
        }
        guard language.range(of: #"^[A-Za-z0-9-]{1,64}$"#, options: .regularExpression) != nil else {
            throw Failure.invalidResult
        }
        self.language = language
        self.solveCaptcha = solveCaptcha
        self.parent = nil
        self.handle = Handle()
        self.transport = Transport(bearerToken: bearerToken, bearerTokenId: bearerTokenId)
        self.origin = origin
        guard let storage = URLSessionConfiguration.ephemeral.httpCookieStorage else { throw Failure.invalidOrigin }
        self.cookies = storage
        self.credentials = credentials
        if bearerToken == nil {
            let restored = try credentials?.load(for: origin).filter { Self.persistentSession($0, origin) } ?? []
            storage.setCookies(restored, for: origin, mainDocumentURL: origin)
        }
    }

    private init(origin: URL, credentials: (any MemohCredentialStore)?, cookies: HTTPCookieStorage,
                 transport: Transport, page: sending Handle, parent: MemohClient) {
        self.origin = origin
        self.credentials = credentials
        self.cookies = cookies
        self.transport = transport
        self.handle = page
        self.parent = parent
        self.language = parent.language
        self.solveCaptcha = parent.solveCaptcha
    }

    public func identity(scope: UInt32) throws -> Identity {
        let data = try dispatch(Data(#"{"op":"identity","scope":\#(scope)}"#.utf8))
        _ = try decode(data)
        return try JSONDecoder().decode(Identity.self, from: data)
    }

    /** Derive an independent request namespace. The account's lease revokes all pages. */
    public func fork(_ identity: Identity, managementTenant: String? = nil) throws -> MemohClient {
        let data = try JSONSerialization.data(withJSONObject: [
            "userId": identity.userId, "tenantId": managementTenant ?? identity.tenantId,
            "scope": identity.scope, "management": managementTenant != nil
        ])
        let pointer = try transport.gate.withLock {
            guard !transport.retired else { throw CancellationError() }
            return data.withUnsafeBytes {
                memoh_client_fork(handle.pointer, $0.bindMemory(to: UInt8.self).baseAddress, data.count)
            }
        }
        guard let pointer else { throw CancellationError() }
        return MemohClient(origin: origin, credentials: credentials, cookies: cookies,
                           transport: transport, page: Handle(pointer), parent: self)
    }

    public typealias Passkey = @Sendable (String) async throws -> String
    public enum Ceremony: Sendable {
        case login, mfa(String), stepUp, register(String)
    }
    public enum Verification: Sendable {
        case passkey(Passkey), totp(String), requestEmail, otp(String), password(String)
    }

    /** Only options JSON goes to the platform authenticator. Keep the challenge and MFA ticket
     * bound to the originating session, including while the platform UI is suspended. */
    public func passkey(scope: UInt32, ceremony: Ceremony, respond: Passkey) async throws -> Reply {
        let begin: MemohCommand
        switch ceremony {
        case .login: begin = try .beginPasskey(scope: scope)
        case .mfa(let ticket): begin = try .beginPasskeyMfa(scope: scope, mfaTicket: ticket)
        case .stepUp: begin = try .beginPasskeyStepUp(scope: scope)
        case .register: begin = try .beginPasskeyRegistration(scope: scope)
        }
        let request = try await execute(begin)
        guard let id = request.challengeId, let options = request.optionsJson else { throw Failure.invalidResult }
        let response = try await respond(options)
        let finish: MemohCommand
        switch ceremony {
        case .login: finish = try .finishPasskey(scope: scope, challengeId: id, credentialAssertionResponseJson: response)
        case .mfa(let ticket): finish = try .finishPasskeyMfa(scope: scope, mfaTicket: ticket, challengeId: id, assertionJson: response)
        case .stepUp: finish = try .finishPasskeyStepUp(scope: scope, challengeId: id, assertionJson: response)
        case .register(let name): finish = try .finishPasskeyRegistration(scope: scope, challengeId: id, nickname: name, credentialCreationResponseJson: response)
        }
        return try await execute(finish)
    }

    private static let polling = TaskLocal(wrappedValue: false)

    /** Scope the opt-out to one caller, including additional provider pages. */
    public func execute(_ command: MemohCommand, passive: Bool) async throws -> Reply {
        try await Self.polling.withValue(passive) { try await execute(command) }
    }

    /** Only an explicit verification request from the core permits a single retry.
     * Return requestEmail to send an optional code. The callback runs again with the new
     * challenge. Dropped replies and ordinary authorization failures are returned immediately. */
    public func execute(_ command: MemohCommand,
                        verify: (@Sendable (Reply) async throws -> Verification)? = nil) async throws -> Reply {
        var input = command.data
        if verify != nil {
            guard var fields = try JSONSerialization.jsonObject(with: input) as? [String: Any] else { throw Failure.invalidResult }
            fields["stepUp"] = true
            input = try JSONSerialization.data(withJSONObject: fields)
        }
        let bytes: Data
        do {
            bytes = try await perform(input)
        } catch Failure.rejected(let code, let status, let detail) {
            guard let verify, let outcome = try JSONSerialization.jsonObject(with: detail) as? [String: Any],
                  outcome["stepUp"] as? Bool == true, let scope = outcome["scope"] as? UInt32
            else { throw Failure.rejected(code, status, detail) }
            var challenge = try await execute(.beginStepUp(scope: scope))
            var proof = try await verify(challenge)
            if case .requestEmail = proof {
                guard challenge.methods?.contains("email_otp") == true, (challenge.challengeId ?? "").isEmpty
                else { throw Failure.invalidResult }
                challenge = try await execute(.beginStepUp(scope: scope, preferredMethod: "email_otp"))
                proof = try await verify(challenge)
            }
            let methods = challenge.methods ?? []
            switch proof {
            case .passkey(let handle) where methods.contains("passkey"):
                _ = try await passkey(scope: scope, ceremony: .stepUp, respond: handle)
            case .otp(let code) where methods.contains("email_otp"):
                guard let id = challenge.challengeId, !id.isEmpty else { throw Failure.invalidResult }
                _ = try await execute(.verifyStepUp(scope: scope, challengeId: id, otpCode: code))
            case .totp(let code) where methods.contains("totp"):
                _ = try await execute(.verifyStepUp(scope: scope, totpCode: code))
            case .password(let value) where methods.contains("password"):
                _ = try await execute(.verifyStepUp(scope: scope, password: value))
            default: throw Failure.invalidResult
            }
            bytes = try await perform(command.data)
        }
        var reply = try JSONDecoder().decode(Reply.self, from: bytes)
        reply.raw = bytes
        return reply
    }

    /** A cached hint constrains the server identity, but can never establish one. */
    public func restoreSession(scope: UInt32) async throws -> Reply {
        var command: [String: Any] = ["op": "restoreSession", "scope": scope]
        if let bytes = try (credentials as? any MemohRecoveryStore)?.read("hint", for: origin) {
            command["hint"] = try JSONSerialization.jsonObject(with: bytes)
        }
        let result = try await perform(JSONSerialization.data(withJSONObject: command))
        var reply = try JSONDecoder().decode(Reply.self, from: result)
        reply.raw = result
        return reply
    }

    /** Persist inside the same gate as logout. A delayed write from a revoked page must not restore data. */
    public func saveCheckpoint(scope: UInt32) throws {
        guard let store = credentials as? any MemohRecoveryStore else { throw Failure.storageUnavailable }
        try transport.gate.withLock {
            let result = try dispatch(Data(#"{"op":"checkpoint","scope":\#(scope)}"#.utf8))
            _ = try decode(result)
            guard let fields = try JSONSerialization.jsonObject(with: result) as? [String: Any],
                  let key = fields["checkpointKey"] as? String, let checkpoint = fields["checkpoint"],
                  let hint = fields["hint"] else { throw Failure.invalidResult }
            try store.write(JSONSerialization.data(withJSONObject: hint), key: "hint", for: origin)
            try store.write(JSONSerialization.data(withJSONObject: checkpoint), key: key, for: origin)
        }
    }

    /** Reopen after restoring the account. The core checks both ownership and the requested conversation. */
    public func reopen(scope: UInt32, conversationId: UUID,
                       onUpdate: @escaping @Sendable (Data) async -> Void = { _ in }) async throws -> Data {
        let id = conversationId.uuidString.lowercased()
        var command: [String: Any] = ["op": "checkpointKey", "scope": scope, "conversationId": id]
        let result = try dispatch(JSONSerialization.data(withJSONObject: command))
        _ = try decode(result)
        guard let key = (try JSONSerialization.jsonObject(with: result) as? [String: Any])?["checkpointKey"] as? String
        else { throw Failure.invalidResult }
        guard let saved = try (credentials as? any MemohRecoveryStore)?.read(key, for: origin)
        else { return try await open(scope: scope, conversationId: conversationId, onUpdate: onUpdate) }
        command["op"] = "recover"
        command["managed"] = true
        command["checkpoint"] = try JSONSerialization.jsonObject(with: saved)
        return try await perform(JSONSerialization.data(withJSONObject: command), onUpdate: onUpdate)
    }

    public func transcript(scope: UInt32, start: Int? = nil, limit: Int = 100) throws -> Transcript {
        var fields: [String: Any] = ["op": "transcript", "scope": scope, "limit": limit]
        fields["start"] = start
        let bytes = try dispatch(JSONSerialization.data(withJSONObject: fields))
        _ = try decode(bytes)
        return try JSONDecoder().decode(Transcript.self, from: bytes)
    }

    /** Read on the display clock. No saved transcript or request payload crosses this boundary. */
    public func view(scope: UInt32) throws -> View {
        let data = try dispatch(Data(#"{"op":"view","scope":\#(scope),"includeText":true}"#.utf8))
        _ = try decode(data)
        return try JSONDecoder().decode(View.self, from: data)
    }

    public func open(scope: UInt32, conversationId: UUID, fresh: Bool = false,
                     onUpdate: @escaping @Sendable (Data) async -> Void = { _ in }) async throws -> Data {
        try await perform(JSONSerialization.data(withJSONObject: [
            "op": fresh ? "new" : "open", "conversationId": conversationId.uuidString.lowercased(),
            "managed": true, "scope": scope
        ]), onUpdate: onUpdate)
    }

    public func send(scope: UInt32, messageId: UUID, text: String, providerId: String? = nil, model: String? = nil,
                     onUpdate: @escaping @Sendable (Data) async -> Void = { _ in }) async throws -> Data {
        var command: [String: Any] = [
            "op": "send", "messageId": messageId.uuidString.lowercased(), "text": text, "scope": scope
        ]
        command["providerId"] = providerId
        command["model"] = model
        return try await perform(JSONSerialization.data(withJSONObject: command), onUpdate: onUpdate)
    }

    public func stop(scope: UInt32) async throws -> Data {
        try await perform(Data(#"{"op":"stop","scope":\#(scope)}"#.utf8))
    }

    /** Ceremony tickets also have a Max-Age. Only the session may survive a restart. */
    private static func persistentSession(_ cookie: HTTPCookie, _ origin: URL) -> Bool {
        guard cookie.isHTTPOnly, !cookie.isSessionOnly, cookie.domain.lowercased() == origin.host?.lowercased(),
              cookie.path == "/", (cookie.expiresDate ?? .distantPast) > Date() else { return false }
        if origin.scheme == "https" { return cookie.isSecure && cookie.name == "__Host-memoh_sid" }
        return cookie.name == "memoh_sid"
    }

    /** The core may have consumed the request already. Keep storage errors distinct
     * from cancellation and network errors when processing its response. */
    private func writeStore(_ write: () throws -> Void) throws {
        do { try write() }
        catch { throw Failure.storageUnavailable }
    }

    /** Use Foundation's cookie policy and roll back under the transport lock so a
     * failed save cannot change what another page sends on its next request. */
    private func applyCookies(_ header: String, for url: URL) throws {
        let incoming = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": header], for: url)
        guard !incoming.isEmpty else { return }
        let previous = cookies.cookies ?? []
        for replacement in incoming {
            for old in previous where old.name == replacement.name && old.path == replacement.path
                && old.domain.caseInsensitiveCompare(replacement.domain) == .orderedSame {
                cookies.deleteCookie(old)
            }
        }
        let valid = incoming.filter { ($0.expiresDate ?? .distantFuture) > Date() }
        cookies.setCookies(valid, for: url, mainDocumentURL: origin)
        do {
            try credentials?.save((cookies.cookies ?? []).filter { Self.persistentSession($0, origin) }, for: origin)
        } catch {
            for cookie in cookies.cookies ?? [] { cookies.deleteCookie(cookie) }
            for cookie in previous { cookies.setCookie(cookie) }
            throw Failure.storageUnavailable
        }
    }

    /** A failed cookie write must not prevent erasure of the recovery slot. */
    private func clearCredentials(erase: Bool = false) throws {
        var failure: Error?
        if let bearer = transport.bearer {
            bearer.withLock { $0 = nil }
        } else {
            for cookie in cookies.cookies ?? [] { cookies.deleteCookie(cookie) }
            do { try credentials?.save([], for: origin) }
            catch { failure = error }
        }
        if let store = credentials as? any MemohRecoveryStore {
            if erase { try store.erase(for: origin) }
            else { try store.write(nil, key: "hint", for: origin) }
        }
        if let failure { throw failure }
    }

    /** A tenant switch or a management reply may revoke a silent stream on another page.
     * Ordinary stream chunks only supersede requests in their own namespace. */
    private func cancelStale(allPages: Bool = true) throws {
        try transport.gate.withLock {
            try transport.delegate.cancel { owner, id in
                guard allPages || owner === handle else { return false }
                return try !isActive(id, on: owner)
            }
        }
    }

    private func route(_ path: String) throws -> URL {
        guard path.range(of: #"^/memoh\.[A-Za-z0-9.]+/[A-Za-z0-9]+$"#, options: .regularExpression) != nil,
              let url = URL(string: path, relativeTo: origin)?.absoluteURL,
              url.scheme == origin.scheme, url.host == origin.host, url.port == origin.port, url.path == path
        else { throw Failure.invalidOrigin }
        return url
    }

    private func take(_ ptr: UnsafeMutablePointer<CChar>?) throws -> Data {
        guard let ptr else { throw Failure.invalidResult }
        defer { memoh_result_free(ptr) }
        return Data(bytes: ptr, count: strlen(ptr))
    }

    private func dispatch(_ data: Data, on owner: Handle? = nil, clearing: Bool = false) throws -> Data {
        try transport.gate.withLock {
            guard clearing || !transport.retired else { throw CancellationError() }
            return try data.withUnsafeBytes {
                try take(memoh_dispatch((owner ?? handle).pointer, $0.bindMemory(to: UInt8.self).baseAddress, data.count))
            }
        }
    }

    private func feed(_ id: UInt32, _ status: UInt16, _ bytes: Data, _ end: Bool, deleting: Bool = false) throws -> Data {
        try transport.gate.withLock {
            guard !transport.retired else { throw CancellationError() }
            let reply = try bytes.withUnsafeBytes {
                try take(memoh_feed(handle.pointer, id, status, $0.bindMemory(to: UInt8.self).baseAddress, bytes.count, end ? 1 : 0))
            }
            struct Effects: Decodable {
                let error, checkpointKey, removeCheckpoint: String?
                let retiredBearer, accountDeleted: Bool?
            }
            let result = try? JSONDecoder().decode(Effects.self, from: reply)
            let deleted = deleting && result?.accountDeleted == true
            if deleted || result?.error == "signed_out" || result?.error == "account_changed" ||
                (transport.bearer != nil && (result?.error == "iam.user_inactive" || result?.retiredBearer == true)) {
                transport.delegate.cancelAll()
                try writeStore { try clearCredentials(erase: deleted) }
            } else {
                try cancelStale(allPages: end)
                if result?.removeCheckpoint != nil, let key = result?.checkpointKey {
                    try writeStore { try (credentials as? any MemohRecoveryStore)?.write(nil, key: key, for: origin) }
                }
            }
            return reply
        }
    }

    private func decode(_ data: Data) throws -> Result {
        let result = try JSONDecoder().decode(Result.self, from: data)
        if let error = result.error {
            if error == "stale_request" || error == "stale_scope" { throw CancellationError() }
            throw Failure.rejected(error, result.status, data)
        }
        return result
    }

    private func isActive(_ id: UInt32, on owner: Handle? = nil) throws -> Bool {
        if transport.retired { return false }
        let request = Data("{\"op\":\"active\",\"id\":\(id)}".utf8)
        let object = try JSONSerialization.jsonObject(with: dispatch(request, on: owner)) as? [String: Any]
        return object?["active"] as? Bool == true
    }

    /** Only publish user-facing events. A plan can contain a credential or an unconfirmed input. */
    private func publish(_ data: Data, _ notify: @Sendable (Data) async -> Void) async throws {
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else { return }
        if let snapshot = object["snapshot"] {
            await notify(try JSONSerialization.data(withJSONObject: snapshot))
        }
        if let changes = object["changes"] as? [Any], !changes.isEmpty {
            await notify(try JSONSerialization.data(withJSONObject: object.filter { ["scope", "changes", "textSlots"].contains($0.key) }))
        }
    }

    private final class Attachment {
        let scope: UInt32
        var observer: Task<Void, Never>?
        var waiters = [UUID: AsyncStream<Void>.Continuation]()

        init(scope: UInt32) { self.scope = scope }
    }

    private var handoff: Attachment?

    /** A page can start its listener as soon as it sees the snapshot. Wait without polling
     * until the temporary observer has removed its request from the core. */
    public func follow(scope: UInt32, onUpdate: @escaping @Sendable (Data) async -> Void) async throws {
        while let handoff, handoff.scope == scope {
            let id = UUID()
            let (released, signal) = AsyncStream<Void>.makeStream()
            handoff.waiters[id] = signal
            defer { handoff.waiters[id] = nil }
            var release = released.makeAsyncIterator()
            _ = await release.next()
            try Task.checkCancellation()
        }
        try await observePage(scope: scope, onUpdate: onUpdate)
    }

    private func observePage(scope: UInt32, onUpdate: @escaping @Sendable (Data) async -> Void) async throws {
        let command = Data("{\"op\":\"follow\",\"scope\":\(scope)}".utf8)
        while true {
            let next: Data
            do {
                next = try await perform(command, onUpdate: onUpdate)
            } catch is CancellationError {
                try Task.checkCancellation()
                let binding = try identity(scope: scope)
                guard !binding.userId.isEmpty, binding.scope == scope else { throw CancellationError() }
                continue
            }
            let object = try JSONSerialization.jsonObject(with: next) as? [String: Any]
            if object?["coalesced"] as? Bool == true {
                try await Task.sleep(nanoseconds: 80_000_000)
            } else if object?["history"] != nil {
                await onUpdate(next)
            } else {
                return
            }
        }
    }

    /** UI ceremonies run outside the transport gate. The core binds each proof to the original
     * scope and selects only untried providers, even after a site policy refresh. */
    public func perform(_ command: Data, onUpdate: @escaping @Sendable (Data) async -> Void = { _ in }) async throws -> Data {
        struct Rejection: Decodable { let scope: UInt32?; let retryCaptcha: Bool? }
        struct Policy: Decodable { let scope: UInt32; let challenge: CaptchaChallenge? }
        var input = command
        var used = Set<String>()
        var refreshed = false
        while true {
            do {
                return try await attempt(input, onUpdate: onUpdate)
            } catch Failure.rejected(let code, let status, let data) {
                let cause = Failure.rejected(code, status, data)
                guard let solveCaptcha,
                      let result = try? JSONDecoder().decode(Rejection.self, from: data),
                      let scope = result.scope, code == "captcha_required" || result.retryCaptcha == true,
                      var payload = try JSONSerialization.jsonObject(with: command) as? [String: Any],
                      let intent = payload["op"] as? String else { throw cause }
                if result.retryCaptcha == true && !refreshed {
                    _ = try await attempt(Data(#"{"op":"site"}"#.utf8), onUpdate: onUpdate)
                    refreshed = true
                }
                let request: [String: Any] = ["op": "captcha", "scope": scope, "intent": intent, "tried": Array(used)]
                let policy = try dispatch(JSONSerialization.data(withJSONObject: request))
                _ = try decode(policy)
                let next = try JSONDecoder().decode(Policy.self, from: policy)
                guard next.scope == scope else { throw CancellationError() }
                guard let challenge = next.challenge else { throw cause }
                let proof = try await solveCaptcha(challenge)
                try Task.checkCancellation()
                guard challenge.providers.contains(where: { $0.provider == proof.provider }),
                      used.insert(proof.provider).inserted else { throw Failure.invalidResult }
                payload["captcha"] = ["scope": scope, "provider": proof.provider, "token": proof.token, "action": challenge.action]
                input = try JSONSerialization.data(withJSONObject: payload)
            }
        }
    }

    /** Join on success, failure and cancellation before a caller can reuse the page. */
    private func attempt(_ command: Data, onUpdate: @escaping @Sendable (Data) async -> Void) async throws -> Data {
        var attachment: Attachment?
        let outcome: Swift.Result<Data, Error>
        do {
            outcome = .success(try await drive(command, onUpdate: onUpdate, attachment: &attachment))
        } catch {
            outcome = .failure(error)
        }
        if let attachment {
            attachment.observer?.cancel()
            await attachment.observer?.value
            if handoff === attachment { handoff = nil }
            for waiter in attachment.waiters.values { waiter.finish() }
        }
        return try outcome.get()
    }

    /** A request may produce another request, for example subscription after admission. */
    private func drive(_ command: Data, onUpdate: @escaping @Sendable (Data) async -> Void,
                       attachment: inout Attachment?) async throws -> Data {
        try Task.checkCancellation()
        let input = try JSONSerialization.jsonObject(with: command) as? [String: Any]
        let op = input?["op"] as? String
        let inputScope = input?["scope"] as? UInt32
        var intent = command
        if op == "logout", transport.bearer != nil, var local = input {
            local["op"] = "invalidate"
            intent = try JSONSerialization.data(withJSONObject: local)
        } else if op == "revokePersonalToken", var local = input {
            let tokenId = input?["tokenId"] as? String
            local["retireBearer"] = transport.bearer != nil &&
                (transport.bearerTokenId == nil || transport.bearerTokenId?.lowercased() == tokenId?.lowercased())
            intent = try JSONSerialization.data(withJSONObject: local)
        }
        var result = try dispatch(intent, clearing: parent == nil && (op == "logout" || op == "invalidate"))
        try cancelStale()
        var logoutHeaders: [String: String]?
        var storageFailure: Error?
        if op == "logout" || op == "invalidate" {
            try transport.gate.withLock {
                if let plan = try decode(result).request {
                    logoutHeaders = HTTPCookie.requestHeaderFields(with: cookies.cookies(for: try route(plan.path)) ?? [])
                }
                transport.delegate.cancelAll()
                do {
                    try writeStore { try clearCredentials(erase: true) }
                } catch {
                    // Send the captured cookie to Logout even if local cleanup must be retried.
                    storageFailure = error
                }
            }
        }
        while true {
            let reply = try decode(result)
            if op == "send", reply.admitted == true,
               let scope = inputScope, let message = input?["messageId"] as? String {
                await onUpdate(try JSONSerialization.data(withJSONObject: [
                    "admitted": true, "scope": scope, "messageId": message
                ]))
            }
            guard let plan = reply.request else {
                if let storageFailure { throw storageFailure }
                return result
            }
            var started = false
            do {
                if attachment == nil, plan.path.hasSuffix("/WatchTurn"),
                   let snapshot = (try JSONSerialization.jsonObject(with: result) as? [String: Any])?["snapshot"] as? [String: Any],
                   let scope = snapshot["scope"] as? UInt32 {
                    attachment = Attachment(scope: scope)
                    handoff = attachment
                }
                try await publish(result, onUpdate)
                if let scope = attachment?.scope, attachment?.observer == nil {
                    attachment?.observer = Task {
                        do { try await self.observePage(scope: scope, onUpdate: onUpdate) }
                        catch is CancellationError {}
                        catch Failure.rejected(_, _, let data) { await onUpdate(data) }
                        catch { await onUpdate(Data(#"{"error":"observation_failed","scope":\#(scope)}"#.utf8)) }
                    }
                }
                try Task.checkCancellation()
                if plan.delayMs > 0 { try await Task.sleep(nanoseconds: plan.delayMs * 1_000_000) }
                guard try isActive(plan.id) else { throw CancellationError() }
                let url = try route(plan.path)
                var request = URLRequest(url: url)
                request.httpMethod = "POST"
                request.allHTTPHeaderFields = plan.headers
                request.setValue(language, forHTTPHeaderField: "Accept-Language")
                if Self.polling.get() && (
                    (op == "directory" && input?["more"] as? Bool != true &&
                        (plan.path == "/memoh.agentsession.v1.AgentObservationService/ListConversations" ||
                         plan.path == "/memoh.agentsession.v1.AgentChatService/GetConversation")) ||
                    (op == "providers" && plan.path == "/memoh.llmrequests.v1.LlmProviderService/ListProviders")
                ) {
                    request.setValue("passive", forHTTPHeaderField: "X-Memoh-Session-Activity")
                }
                request.httpBody = plan.bodyBase64
                let (task, packets) = try transport.gate.withLock {
                    guard try isActive(plan.id) else { throw CancellationError() }
                    if op == "send", plan.path.hasSuffix("/SubmitControl"), credentials is any MemohRecoveryStore {
                        guard let scope = inputScope else { throw Failure.invalidResult }
                        do { try saveCheckpoint(scope: scope) }
                        catch is CancellationError { throw CancellationError() }
                        catch { throw Failure.checkpointFailed }
                    }
                    if let bearer = transport.bearer {
                        guard let token = bearer.withLock({ $0 }) else { throw CancellationError() }
                        request.setValue(nil, forHTTPHeaderField: "Cookie")
                        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
                    } else {
                        for (name, value) in logoutHeaders ?? HTTPCookie.requestHeaderFields(with: cookies.cookies(for: url) ?? []) {
                            request.setValue(value, forHTTPHeaderField: name)
                        }
                    }
                    let task = transport.dataTask(with: request)
                    return (task, transport.delegate.register(task, owner: handle, id: plan.id))
                }
                defer {
                    transport.delegate.close(task)
                    task.cancel()
                }
                started = true
                task.resume()
                var status: UInt16 = 0
                let deleting = plan.path.hasSuffix("/DeleteMyAccount")
                var advanced = false
                for try await packet in packets {
                    try Task.checkCancellation()
                    guard try isActive(plan.id) else { throw CancellationError() }
                    switch packet {
                    case .response(let http):
                        guard http.url == url else { throw Failure.invalidOrigin }
                        status = UInt16(clamping: http.statusCode)
                        // Let the core revoke expired sessions before any fallible storage operation.
                        if (200..<300).contains(status), transport.bearer == nil, op != "logout", !deleting,
                           let header = http.value(forHTTPHeaderField: "Set-Cookie") {
                            try transport.gate.withLock {
                                guard try isActive(plan.id) else { throw CancellationError() }
                                try applyCookies(header, for: url)
                            }
                        }
                    case .chunk(let data):
                        defer { transport.delegate.consumed(task, bytes: data.count) }
                        result = try feed(plan.id, status, data, false)
                        let decoded = try decode(result)
                        if decoded.request != nil { advanced = true }
                        else {
                            try await publish(result, onUpdate)
                            advanced = decoded.ended == true
                        }
                    }
                    if advanced { break }
                }
                try Task.checkCancellation()
                if !advanced { result = try feed(plan.id, status, Data(), true, deleting: deleting) }
            } catch {
                if !started {
                    _ = try? dispatch(Data("{\"op\":\"cancel\",\"id\":\(plan.id),\"started\":false}".utf8))
                    throw error
                }
                if Task.isCancelled || error is CancellationError || (try? isActive(plan.id)) == false {
                    if let failure = error as? Failure { throw failure }
                    _ = try? dispatch(Data("{\"op\":\"cancel\",\"id\":\(plan.id),\"started\":\(started)}".utf8))
                    throw CancellationError()
                }
                if error is URLError {
                    result = try feed(plan.id, 0, Data(), true)
                } else {
                    _ = try? dispatch(Data("{\"op\":\"cancel\",\"id\":\(plan.id),\"started\":\(started)}".utf8))
                    throw error
                }
            }
            if let storageFailure { throw storageFailure }
        }
    }
}
