@testable import CEPCore
import Darwin
import XCTest

final class Argon6BrokerTests: XCTestCase {
    private func call(_ path: String, op: String) throws -> Data? {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        defer { close(fd) }
        var address = sockaddr_un(); address.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8) + [0]
        _ = withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
        let connected = withUnsafePointer(to: &address) { p in
            p.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard connected == 0 else { throw Argon6Error("connect") }
        var timeout = timeval(tv_sec: 5, tv_usec: 0)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
        let payload = try JSONSerialization.data(withJSONObject: ["op": op, "keyID": UUID().uuidString])
        var length = UInt32(payload.count).bigEndian
        var frame = Data(bytes: &length, count: 4); frame.append(payload)
        _ = frame.withUnsafeBytes { write(fd, $0.baseAddress, $0.count) }
        var size = [UInt8](repeating: 0, count: 4)
        guard read(fd, &size, 4) == 4 else { return nil }
        let n = size.reduce(0) { ($0 << 8) | Int($1) }
        var reply = [UInt8](repeating: 0, count: n)
        var got = 0
        while got < n { let r = reply.withUnsafeMutableBytes { read(fd, $0.baseAddress!.advanced(by: got), n - got) }; guard r > 0 else { break }; got += r }
        return Data(reply.prefix(got))
    }

    private func selfPath() -> String {
        var buffer = [CChar](repeating: 0, count: 4096)
        _ = proc_pidpath(getpid(), &buffer, UInt32(buffer.count))
        return String(cString: buffer)
    }

    func testForeignPeerIsRejectedWithoutReply() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("b6-\(UUID().uuidString.prefix(6))")
        let broker = try Argon6Broker(directory: dir, allowedPeer: "/nonexistent/argon6-platform")
        defer { broker.stop(); try? FileManager.default.removeItem(at: dir) }
        XCTAssertNil(try call(broker.path, op: "load"))
        let mode = try FileManager.default.attributesOfItem(atPath: broker.path)[.posixPermissions] as? Int
        XCTAssertEqual(mode, 0o600)
    }

    func testAllowedPeerGetsReply() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("b6-\(UUID().uuidString.prefix(6))")
        let broker = try Argon6Broker(directory: dir, allowedPeer: selfPath())
        defer { broker.stop(); try? FileManager.default.removeItem(at: dir) }
        // Неизвестная операция: ответ с ошибкой, ключи и Keychain не затрагиваются.
        let reply = try XCTUnwrap(try call(broker.path, op: "unknown"))
        let object = try XCTUnwrap(try JSONSerialization.jsonObject(with: reply) as? [String: Any])
        XCTAssertNotNil(object["error"] as? String)
    }

    func testMissingHelperIsReportedAndPathSurvivesRestart() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("b6-\(UUID().uuidString.prefix(6))")
        defer { try? FileManager.default.removeItem(at: dir) }
        let first = try Argon6Broker(directory: dir, allowedPeer: nil)
        let reply = try XCTUnwrap(try call(first.path, op: "load"))
        let object = try XCTUnwrap(try JSONSerialization.jsonObject(with: reply) as? [String: Any])
        XCTAssertTrue((object["error"] as? String ?? "").contains("argon6-platform"))
        // Падение приложения оставляет сокет: новый брокер занимает тот же путь.
        let second = try Argon6Broker(directory: dir, allowedPeer: selfPath())
        defer { second.stop() }
        XCTAssertEqual(first.path, second.path)
        XCTAssertNotNil(try call(second.path, op: "unknown"))
    }
}

/// Сквозная регистрация на настоящем Secure Enclave. Запуск:
/// ARGON6_SE_E2E=<каталог с argon6-platform и cep-ca> swift test --filter Argon6SecureEnclaveTests
final class Argon6SecureEnclaveTests: XCTestCase {
    private func run(_ tool: String, _ args: [String], env: [String: String] = [:]) throws -> Data {
        let process = Process(); let out = Pipe(); let err = Pipe()
        process.executableURL = URL(fileURLWithPath: tool)
        process.arguments = args
        process.environment = ProcessInfo.processInfo.environment.merging(env) { $1 }
        process.standardOutput = out; process.standardError = err
        try process.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        let diagnostic = String(data: err.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
        process.waitUntilExit()
        guard process.terminationStatus == 0 else { throw Argon6Error("\(tool) \(args.first ?? ""): \(diagnostic)") }
        return data
    }

    func testEnrollmentWithSecureEnclave() throws {
        guard let bin = ProcessInfo.processInfo.environment["ARGON6_SE_E2E"] else { throw XCTSkip("ARGON6_SE_E2E не задан") }
        let helper = "\(bin)/argon6-platform", ca = "\(bin)/cep-ca"
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("se6-\(UUID().uuidString.prefix(6))")
        defer { try? FileManager.default.removeItem(at: dir) }
        let broker = try Argon6Broker(directory: dir.appendingPathComponent("v6"), allowedPeer: helper)
        defer { broker.stop() }
        let profile = UUID().uuidString
        let tag = "local.cep.argon6.\(profile.lowercased())"
        defer {
            for service in ["local.cep.argon6.key", "local.cep.argon6.state"] {
                SecItemDelete([kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: tag] as CFDictionary)
            }
        }
        let env = ["ARGON_MASTER_PASSWORD": "stand-only-password-\(UUID().uuidString)"]
        let pki = dir.appendingPathComponent("pki").path
        _ = try run(ca, ["-state", pki, "-action", "bootstrap"], env: env)
        _ = try run(ca, ["-state", pki, "-action", "publish-trust", "-publish", dir.appendingPathComponent("pub").path], env: env)
        try broker.keys.ensureKey(profile)
        let bundle = dir.appendingPathComponent("pub/bundle.json").path
        let request = try run(helper, ["-action", "request", "-socket", broker.path, "-key", profile, "-input", bundle])
        let requestFile = dir.appendingPathComponent("request.json")
        try request.write(to: requestFile)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: requestFile.path)
        let answer = dir.appendingPathComponent("answer.json").path
        _ = try run(ca, ["-state", pki, "-action", "enroll-client", "-request", requestFile.path, "-output", answer], env: env)
        _ = try run(helper, ["-action", "import", "-socket", broker.path, "-key", profile, "-input", answer])
        // Ответ CA не содержит закрытого ключа, а состояние в Keychain — только публичное.
        let state = String(data: try broker.keys.load(profile), encoding: .utf8) ?? ""
        XCTAssertFalse(state.contains("Private"))
        XCTAssertTrue(state.contains("EdSignature"))
        // Повторный import того же ответа допустим, а другой профиль (другой ключ SE) ответ не примет.
        _ = try run(helper, ["-action", "import", "-socket", broker.path, "-key", profile, "-input", answer])
        let other = UUID().uuidString
        try broker.keys.ensureKey(other)
        defer {
            SecItemDelete([kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: "local.cep.argon6.key", kSecAttrAccount as String: "local.cep.argon6.\(other.lowercased())"] as CFDictionary)
        }
        XCTAssertThrowsError(try run(helper, ["-action", "import", "-socket", broker.path, "-key", other, "-input", answer]))
    }
}
