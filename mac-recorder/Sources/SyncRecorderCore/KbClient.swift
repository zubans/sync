import Foundation

/// Сессия KB кончилась (или её не было) — нужен повторный вход.
public struct KbUnauthorizedError: Error, LocalizedError {
    public var errorDescription: String? { "Нужно войти в базу знаний" }
}

public struct KbError: Error, LocalizedError {
    public var message: String
    public var code: Int
    public var errorDescription: String? { message }
}

/// Ответы KB, только нужные поля (остальные игнорируются) — как `KbModels` на Android.
public struct KbUser: Decodable {
    public var username: String
    public var displayName: String?
}

public struct KbProject: Decodable, Identifiable, Equatable {
    public var id: Int
    public var slug: String
    public var key: String?
    public var name: String
}

public struct KbMeeting: Decodable {
    public var id: Int
    public var title: String?
    public var status: String?
}

public struct KbSettings: Decodable {
    public var audioMaxMinutes: Int = 60
}

private struct KbSignedUpload: Decodable {
    var url: String
    var headers: [String: String]?
    var key: String
}

private struct KbModelOptions: Decodable {
    var preselectedModelId: Int?
}

private struct KbLoginRequest: Encodable {
    var username: String
    var password: String
}

private struct KbNewMeeting: Encodable {
    var title: String
    var date: String
}

private struct KbAttachAudio: Encodable {
    var key: String
    var modelId: Int?
}

private struct KbSignRequest: Encodable {
    var filename: String
    var contentType: String
}

/// Вход в KB и сессия. KB выдаёт cookie-сессию на 30 дней (`POST /api/login`); токены API для
/// создания встречи и прикрепления аудио не годятся — как в Android-клиенте.
/// Пароль не хранится: cookie лежат в UserDefaults приложения (переживают перезапуск),
/// когда сессия кончится — нужен повторный вход. Адрес по умолчанию — тот же сервер KB,
/// что указан в проектных правилах рабочего пространства.
public final class KbSession {
    public static let defaultURL = "http://192.168.1.119:8580"

    private let defaults: UserDefaults
    private static let keyURL = "kb.url"
    private static let keyUser = "kb.user"
    private static let keyCookies = "kb.cookies"
    private static let keyProject = "kb.project"
    private static let keyMaxMinutes = "kb.audioMaxMinutes"

    public init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        restoreCookies()
    }

    public var baseUrl: String {
        get { defaults.string(forKey: Self.keyURL) ?? Self.defaultURL }
        set { defaults.set(newValue.trimmingCharacters(in: .whitespacesAndNewlines)
            .trimmingCharacters(in: CharacterSet(charactersIn: "/")), forKey: Self.keyURL) }
    }

    public var user: String? {
        get { defaults.string(forKey: Self.keyUser) }
        set { defaults.set(newValue, forKey: Self.keyUser) }
    }

    public var isLoggedIn: Bool { user != nil }

    /// Последний выбранный проект — предвыбирается в окне после записи.
    public var projectSlug: String? {
        get { defaults.string(forKey: Self.keyProject) }
        set { defaults.set(newValue, forKey: Self.keyProject) }
    }

    /// Лимит длины записи на сервере (`audioMaxMinutes`) — по нему режем длинные встречи.
    public var audioMaxMinutes: Int {
        get { let value = defaults.integer(forKey: Self.keyMaxMinutes); return value > 0 ? value : 60 }
        set { defaults.set(newValue, forKey: Self.keyMaxMinutes) }
    }

    func signedIn(_ username: String) {
        user = username
        persistCookies()
    }

    func signedOut() {
        defaults.removeObject(forKey: Self.keyUser)
        defaults.removeObject(forKey: Self.keyCookies)
        for cookie in HTTPCookieStorage.shared.cookies ?? [] {
            HTTPCookieStorage.shared.deleteCookie(cookie)
        }
    }

    private func persistCookies() {
        guard let url = URL(string: baseUrl) else { return }
        let cookies = (HTTPCookieStorage.shared.cookies(for: url) ?? [])
            .filter { ($0.expiresDate ?? .distantFuture) > Date() }
            .map { "\($0.name)=\($0.value)" }
        defaults.set(cookies, forKey: Self.keyCookies)
    }

    private func restoreCookies() {
        guard let url = URL(string: baseUrl),
              let stored = defaults.stringArray(forKey: Self.keyCookies) else { return }
        for entry in stored {
            let parts = entry.split(separator: "=", maxSplits: 1).map(String.init)
            guard parts.count == 2,
                  let cookie = HTTPCookie(properties: [
                      .name: parts[0], .value: parts[1], .domain: url.host ?? "", .path: "/",
                      .expires: Date().addingTimeInterval(30 * 24 * 3600),
                  ]) else { continue }
            HTTPCookieStorage.shared.setCookie(cookie)
        }
    }

    func captureCookies(from url: URL) {
        persistCookies()
        _ = url
    }
}

/// REST API KB: вход, проекты, создание встречи и загрузка аудио в хранилище по подписанной ссылке.
/// Все вызовы — от имени вошедшего пользователя (cookie-сессия), как Android `KbApi`.
public final class KbApi {
    public let session: KbSession
    private let urlSession: URLSession
    private let uploadSession: URLSession

    private static let audioType = "audio/mp4"

    public init(session: KbSession) {
        self.session = session
        let configuration = URLSessionConfiguration.default
        configuration.timeoutIntervalForRequest = 30
        urlSession = URLSession(configuration: configuration)
        let uploadConfiguration = URLSessionConfiguration.default
        uploadConfiguration.timeoutIntervalForRequest = 600
        uploadConfiguration.timeoutIntervalForResource = 1200
        uploadSession = URLSession(configuration: uploadConfiguration)
    }

    public func login(username: String, password: String) async throws {
        let user: KbUser = try await call(post("/api/login",
            body: KbLoginRequest(username: username.trimmingCharacters(in: .whitespaces), password: password)),
            authFailureIsLoginError: true)
        session.signedIn(user.username)
        if let settings: KbSettings = try? await settings() {
            session.audioMaxMinutes = settings.audioMaxMinutes
        }
    }

    public func logout() async {
        _ = try? await callRaw(post("/api/logout", body: EmptyBody()), authFailure: false)
        session.signedOut()
    }

    public func me() async throws -> KbUser? {
        do {
            let user: KbUser = try await call(get("/api/me"), authFailure: false)
            session.signedIn(user.username)
            return user
        } catch let error as KbError where error.code == 401 {
            return nil
        }
    }

    public func projects() async throws -> [KbProject] {
        try await call(get("/api/projects"))
    }

    public func settings() async throws -> KbSettings {
        try await call(get("/api/settings"))
    }

    @discardableResult
    public func createMeeting(slug: String, title: String, date: String) async throws -> KbMeeting {
        try await call(post("/api/projects/\(slug)/meetings", body: KbNewMeeting(title: title, date: date)))
    }

    /// Модель расшифровки по умолчанию для проекта и встречи — та же, что предлагает веб-интерфейс.
    public func defaultTranscriptionModel(slug: String, meetingId: Int) async -> Int? {
        let options: KbModelOptions? = try? await call(
            get("/api/model-options?task=transcription&project=\(slug)&meeting=\(meetingId)"))
        return options?.preselectedModelId
    }

    /// Файл уходит прямо в хранилище S3 по подписанной ссылке, в обход API (там лимит 55 МБ).
    public func uploadAudio(file: URL) async throws -> String {
        let signed: KbSignedUpload = try await call(post("/api/uploads/sign",
            body: KbSignRequest(filename: file.lastPathComponent, contentType: Self.audioType)))
        guard let url = URL(string: signed.url) else {
            throw KbError(message: "KB вернула нечитаемую ссылку загрузки", code: 0)
        }
        let contentType = signed.headers?["Content-Type"] ?? Self.audioType
        var request = URLRequest(url: url)
        request.httpMethod = "PUT"
        request.setValue(contentType, forHTTPHeaderField: "Content-Type")
        for (name, value) in signed.headers ?? [:] where name.lowercased() != "content-type" {
            request.setValue(value, forHTTPHeaderField: name)
        }
        let data = try Data(contentsOf: file)
        let (_, response) = try await uploadSession.upload(for: request, from: data)
        guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            let code = (response as? HTTPURLResponse)?.statusCode ?? 0
            throw KbError(message: "Хранилище KB не приняло файл: HTTP \(code)", code: code)
        }
        return signed.key
    }

    /// Прикрепить загруженный файл к встрече и запустить расшифровку.
    /// 409 — встреча уже обрабатывается: прошлая попытка дошла, повторять не нужно.
    public func attachAudio(meetingId: Int, key: String, modelId: Int?) async throws {
        do {
            let _: KbMeeting = try await call(post("/api/meetings/\(meetingId)/audio",
                                                   body: KbAttachAudio(key: key, modelId: modelId)))
        } catch let error as KbError where error.code == 409 {
            // Уже прикреплено.
        }
    }

    // MARK: - Транспорт

    private struct EmptyBody: Encodable {}

    private func get(_ path: String) -> URLRequest {
        var request = URLRequest(url: URL(string: session.baseUrl + path)!)
        request.httpMethod = "GET"
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        return request
    }

    private func post<T: Encodable>(_ path: String, body: T) -> URLRequest {
        var request = URLRequest(url: URL(string: session.baseUrl + path)!)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.httpBody = try? JSONEncoder().encode(body)
        return request
    }

    private func call<T: Decodable>(_ request: URLRequest, authFailure: Bool = true,
                                    authFailureIsLoginError: Bool = false) async throws -> T {
        let (data, response) = try await perform(request)
        let http = response as? HTTPURLResponse
        let code = http?.statusCode ?? 0
        if code == 401 {
            if authFailureIsLoginError {
                throw KbError(message: "Неверный логин или пароль", code: 401)
            }
            if authFailure {
                session.signedOut()
                throw KbUnauthorizedError()
            }
            throw KbError(message: "Нужно войти в базу знаний", code: 401)
        }
        guard (200..<300).contains(code) else {
            throw KbError(message: errorMessage(code: code, data: data), code: code)
        }
        if data.isEmpty { throw KbError(message: "KB вернула пустой ответ", code: code) }
        return try JSONDecoder().decode(T.self, from: data)
    }

    private func callRaw(_ request: URLRequest, authFailure: Bool) async throws -> Data {
        let (data, _) = try await perform(request)
        return data
    }

    private func perform(_ request: URLRequest) async throws -> (Data, URLResponse) {
        let result = try await urlSession.data(for: request)
        if let url = request.url {
            session.captureCookies(from: url)
        }
        return result
    }

    private func errorMessage(code: Int, data: Data) -> String {
        if let object = try? JSONSerialization.jsonObject(with: data),
           let dictionary = object as? [String: Any],
           let error = dictionary["error"] as? String, !error.isEmpty {
            return error
        }
        return "KB ответила ошибкой \(code)"
    }
}
