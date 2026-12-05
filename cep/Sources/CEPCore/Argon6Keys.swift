import Foundation
import Security
import CryptoKit

/// Каждый профиль получает отдельный ключ Secure Enclave; программного fallback нет.
/// Сам ключ не покидает SE: в Keychain лежит только его обёртка (dataRepresentation),
/// пригодная лишь для Secure Enclave этого Mac. Постоянный SecKey в Keychain требует
/// entitlement настоящей подписи, а CEP собирается с ad-hoc подписью.
public final class Argon6Keys: @unchecked Sendable {
    private let lock = NSLock()
    public init() {}
    private func identifier(_ id: String) throws -> String {
        guard let uuid = UUID(uuidString: id) else { throw Argon6Error("Неверный ID профиля") }
        return "local.cep.argon6.\(uuid.uuidString.lowercased())"
    }
    private func keyQuery(_ id: String) throws -> [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: "local.cep.argon6.key", kSecAttrAccount as String: try identifier(id)]
    }
    private func key(_ id: String, create: Bool = false) throws -> SecureEnclave.P256.Signing.PrivateKey {
        guard SecureEnclave.isAvailable else { throw Argon6Error("Secure Enclave недоступен на этом Mac") }
        var query = try keyQuery(id); query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecSuccess, let blob = result as? Data {
            return try SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: blob)
        }
        guard status == errSecItemNotFound && create else { throw Argon6Error("Ключ Secure Enclave недоступен: \(status)") }
        var error: Unmanaged<CFError>?
        guard let access = SecAccessControlCreateWithFlags(nil, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly, [.privateKeyUsage], &error) else {
            throw error!.takeRetainedValue() as Error
        }
        let generated = try SecureEnclave.P256.Signing.PrivateKey(accessControl: access)
        var item = try keyQuery(id)
        item[kSecValueData as String] = generated.dataRepresentation
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let added = SecItemAdd(item as CFDictionary, nil)
        guard added == errSecSuccess else { throw Argon6Error("Keychain: \(added)") }
        return generated
    }
    public func ensureKey(_ id: String) throws { lock.lock(); defer { lock.unlock() }; _ = try key(id, create: true) }
    /// Несжатая точка P-256 (65 байт), как elliptic.Marshal в Go.
    public func publicKey(_ id: String) throws -> Data {
        lock.lock(); defer { lock.unlock() }
        return try key(id).publicKey.x963Representation
    }
    /// DER ECDSA над готовым SHA-256 digest; Go-сторона проверяет подпись до отправки.
    public func sign(_ id: String, digest: Data) throws -> Data {
        lock.lock(); defer { lock.unlock() }
        guard digest.count == 32 else { throw Argon6Error("Ожидается SHA-256 digest") }
        return try key(id).signature(for: PrecomputedSHA256(bytes: Array(digest))).derRepresentation
    }
    private func stateQuery(_ id: String) throws -> [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: "local.cep.argon6.state", kSecAttrAccount as String: try identifier(id)]
    }
    public func load(_ id: String) throws -> Data {
        lock.lock(); defer { lock.unlock() }
        var query = try stateQuery(id); query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return Data() }
        guard status == errSecSuccess, let data = result as? Data else { throw Argon6Error("Keychain: \(status)") }
        return data
    }
    public func save(_ id: String, data: Data) throws {
        lock.lock(); defer { lock.unlock() }
        guard data.count <= 262144 else { throw Argon6Error("Состояние v6 слишком велико") }
        let query = try stateQuery(id)
        var status = SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if status == errSecItemNotFound {
            var item = query; item[kSecValueData as String] = data
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            status = SecItemAdd(item as CFDictionary, nil)
        }
        guard status == errSecSuccess else { throw Argon6Error("Keychain: \(status)") }
    }
}
public struct Argon6Error: LocalizedError {
    public let message: String
    public init(_ message: String) { self.message = message }
    public var errorDescription: String? { message }
}

/// Готовый SHA-256 digest для подписи в Secure Enclave без повторного хеширования.
struct PrecomputedSHA256: Digest {
    static var byteCount: Int { 32 }
    let bytes: [UInt8]
    func withUnsafeBytes<R>(_ body: (UnsafeRawBufferPointer) throws -> R) rethrows -> R { try bytes.withUnsafeBytes(body) }
    func makeIterator() -> Array<UInt8>.Iterator { bytes.makeIterator() }
    var description: String { "SHA256 digest" }
}
