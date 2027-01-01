import CryptoKit
import Foundation
import Security

/** Use a stable application-generated slot per account. Each origin gets a separate
 * Keychain service so explicit sign-out can also remove drafts for inactive tenants. */
public struct MemohKeychain: MemohRecoveryStore {
    public enum Failure: Error {
        case insecureOrigin, invalidRecord, keychain(OSStatus)
    }

    private struct Session: Codable {
        let value: String
        let expiry: Date
    }

    private let slot: UUID
    public init(slot: UUID) { self.slot = slot }

    private func query(_ origin: URL, _ key: String? = nil) throws -> [String: Any] {
        guard origin.scheme == "https", let host = origin.host else { throw Failure.insecureOrigin }
        let port = origin.port ?? 443
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: "org.memoh.v1.\(slot.uuidString).\(host.lowercased()):\(port)",
            kSecAttrSynchronizable as String: false
        ]
        if let key { query[kSecAttrAccount as String] = Data(SHA256.hash(data: Data(key.utf8))).base64EncodedString() }
        return query
    }

    public func read(_ key: String, for origin: URL) throws -> Data? {
        var attributes = try query(origin, key)
        attributes[kSecReturnData as String] = true
        attributes[kSecMatchLimit as String] = kSecMatchLimitOne
        var value: CFTypeRef?
        let result = SecItemCopyMatching(attributes as CFDictionary, &value)
        if result == errSecItemNotFound { return nil }
        guard result == errSecSuccess, let data = value as? Data else { throw Failure.keychain(result) }
        return data
    }

    public func write(_ value: Data?, key: String, for origin: URL) throws {
        let attributes = try query(origin, key)
        guard let value else { return try remove(attributes) }
        let fields: [String: Any] = [
            kSecValueData as String: value,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        var result = SecItemUpdate(attributes as CFDictionary, fields as CFDictionary)
        if result == errSecItemNotFound {
            result = SecItemAdd(attributes.merging(fields) { _, new in new } as CFDictionary, nil)
        }
        guard result == errSecSuccess else { throw Failure.keychain(result) }
    }

    private func remove(_ attributes: [String: Any]) throws {
        let result = SecItemDelete(attributes as CFDictionary)
        guard result == errSecSuccess || result == errSecItemNotFound else { throw Failure.keychain(result) }
    }

    public func erase(for origin: URL) throws { try remove(query(origin)) }

    public func load(for origin: URL) throws -> [HTTPCookie] {
        guard let bytes = try read("credential", for: origin) else { return [] }
        let session = try JSONDecoder().decode(Session.self, from: bytes)
        let lifetime = Int(session.expiry.timeIntervalSinceNow)
        guard lifetime > 0 else {
            try write(nil, key: "credential", for: origin)
            return []
        }
        guard !session.value.contains(where: { $0 == ";" || $0.isNewline }) else { throw Failure.invalidRecord }
        let line = "__Host-memoh_sid=\(session.value); Path=/; Secure; HttpOnly; Max-Age=\(lifetime)"
        let cookies = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": line], for: origin)
        guard cookies.count == 1, cookies[0].value == session.value else { throw Failure.invalidRecord }
        return cookies
    }

    public func save(_ cookies: [HTTPCookie], for origin: URL) throws {
        guard let cookie = cookies.first else { return try write(nil, key: "credential", for: origin) }
        guard cookies.count == 1, cookie.name == "__Host-memoh_sid", cookie.isSecure, cookie.isHTTPOnly,
              cookie.path == "/", cookie.domain.lowercased() == origin.host?.lowercased(),
              let expiry = cookie.expiresDate else { throw Failure.invalidRecord }
        let data = try JSONEncoder().encode(Session(value: cookie.value, expiry: expiry))
        try write(data, key: "credential", for: origin)
    }
}
