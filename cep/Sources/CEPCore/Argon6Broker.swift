import Foundation
import Darwin

/// IPC доступен только владельцу приватного каталога и root-помощнику CEP.
/// По сокету передаются дайджесты/публичное состояние, но не закрытые ключи.
public final class Argon6Broker: @unchecked Sendable {
    public let path: String
    public let keys = Argon6Keys()
    private var descriptor: Int32 = -1
    private let queue = DispatchQueue(label: "local.cep.argon6.broker")
    private struct Request: Decodable { let op: String; let keyID: String; let data: Data? }
    private struct Reply: Encodable { let data: Data; let error: String? }
    /// Подписывать разрешено только помощнику v6 из того же места, что нашёл CEP.
    private let allowedPeer: String?
    public init(directory: URL, allowedPeer: String? = Tool.argon6Platform.locate()) throws {
        self.allowedPeer = allowedPeer.map { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        // Путь постоянный: работающий помощник v6 находит брокер и после перезапуска приложения.
        path = directory.appendingPathComponent("argon6.sock").path
        var address = sockaddr_un(); address.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8) + [0]
        guard bytes.count <= MemoryLayout.size(ofValue: address.sun_path) else { throw Argon6Error("Путь IPC слишком длинный") }
        _ = withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
        var existing = stat()
        if lstat(path, &existing) == 0 {
            guard existing.st_mode & S_IFMT == S_IFSOCK else { throw Argon6Error("Путь IPC занят не сокетом: \(path)") }
            unlink(path) // сокет прежнего запуска
        }
        descriptor = socket(AF_UNIX, SOCK_STREAM, 0)
        guard descriptor >= 0 else { throw Argon6Error("Не удалось создать IPC") }
        let bound = withUnsafePointer(to: &address) { p in p.withMemoryRebound(to: sockaddr.self, capacity: 1) { Darwin.bind(descriptor, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) } }
        guard bound == 0, chmod(path, 0o600) == 0, listen(descriptor, 16) == 0 else {
            close(descriptor); descriptor = -1; unlink(path); throw Argon6Error("Не удалось открыть IPC")
        }
        queue.async { [weak self] in self?.serve() }
    }
    public func stop() { if descriptor >= 0 { shutdown(descriptor, SHUT_RDWR); close(descriptor); descriptor = -1; unlink(path) } }
    private func exact(_ fd: Int32, _ count: Int) throws -> Data {
        var data = Data(count: count)
        try data.withUnsafeMutableBytes { raw in
            var offset = 0
            while offset < count { let n = Darwin.read(fd, raw.baseAddress!.advanced(by: offset), count-offset); guard n > 0 else { throw Argon6Error("IPC закрыт") }; offset += n }
        }
        return data
    }
    /// Путь исполняемого файла процесса на другом конце сокета (LOCAL_PEERPID).
    private func peerPath(_ fd: Int32) -> String? {
        var pid: pid_t = 0
        var size = socklen_t(MemoryLayout<pid_t>.size)
        guard getsockopt(fd, SOL_LOCAL, LOCAL_PEERPID, &pid, &size) == 0, pid > 0 else { return nil }
        var buffer = [CChar](repeating: 0, count: 4096)
        guard proc_pidpath(pid, &buffer, UInt32(buffer.count)) > 0 else { return nil }
        return URL(fileURLWithPath: String(cString: buffer)).resolvingSymlinksInPath().path
    }
    private func send(_ fd: Int32, _ reply: Reply) {
        guard let payload = try? JSONEncoder().encode(reply) else { return }
        var length = UInt32(payload.count).bigEndian
        var framed = Data(bytes: &length, count: 4); framed.append(payload)
        framed.withUnsafeBytes { raw in
            var offset = 0
            while offset < raw.count { let n = Darwin.write(fd, raw.baseAddress!.advanced(by: offset), raw.count-offset); if n <= 0 { break }; offset += n }
        }
    }
    private func serve() {
        while descriptor >= 0 {
            let fd = accept(descriptor, nil, nil)
            if fd < 0 { return }
            var timeout = timeval(tv_sec: 15, tv_usec: 0)
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
            setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
            var noSignal: Int32 = 1
            setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSignal, socklen_t(MemoryLayout<Int32>.size))
            guard let allowed = allowedPeer else {
                send(fd, Reply(data: Data(), error: "Помощник v6 (argon6-platform) не найден в сборке CEP"))
                close(fd); continue
            }
            guard peerPath(fd) == allowed else { close(fd); continue }
            do {
                let size = try exact(fd, 4).reduce(UInt32(0)) { ($0 << 8) | UInt32($1) }
                guard size <= 400000 else { throw Argon6Error("IPC пакет слишком велик") }
                let request = try JSONDecoder().decode(Request.self, from: exact(fd, Int(size)))
                let reply: Reply
                do {
                    let data: Data
                    switch request.op {
                    case "public": data = try keys.publicKey(request.keyID)
                    case "sign": data = try keys.sign(request.keyID, digest: request.data ?? Data())
                    case "load": data = try keys.load(request.keyID)
                    case "save": try keys.save(request.keyID, data: request.data ?? Data()); data = Data()
                    default: throw Argon6Error("Неизвестная операция IPC")
                    }
                    reply = Reply(data: data, error: nil)
                } catch { reply = Reply(data: Data(), error: error.localizedDescription) }
                send(fd, reply)
            } catch { /* Повреждённый или оборванный локальный запрос не останавливает брокер. */ }
            close(fd)
        }
    }
}
