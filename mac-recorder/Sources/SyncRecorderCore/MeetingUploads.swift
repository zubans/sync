import Foundation

/// Очередь отправки записей в KB. Аудио и его метаданные (`<имя>.json` рядом) лежат в
/// `Application Support/SyncRecorder/kb-meetings/` и переживают перезапуск.
/// Файл удаляется только после того, как KB приняла аудио; если сессия кончилась,
/// запись ждёт — после входа отправка возобновляется. Аналог `MeetingUploads` на Android,
/// только без WorkManager: повторы запускает приложение при старте и после входа.
public enum MeetingUploads {
    public static func defaultDir() -> URL {
        let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
        return support.appendingPathComponent("SyncRecorder/kb-meetings", isDirectory: true)
    }

    public static func metaURL(forAudio url: URL) -> URL {
        url.deletingPathExtension().appendingPathExtension("json")
    }

    public static func save(_ pending: PendingMeeting, forAudio url: URL) {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        if let data = try? encoder.encode(pending) {
            try? data.write(to: metaURL(forAudio: url), options: .atomic)
        }
    }

    public static func load(forAudio url: URL) -> PendingMeeting? {
        guard let data = try? Data(contentsOf: metaURL(forAudio: url)) else { return nil }
        return try? JSONDecoder().decode(PendingMeeting.self, from: data)
    }

    public static func remove(audio url: URL) {
        try? FileManager.default.removeItem(at: url)
        try? FileManager.default.removeItem(at: metaURL(forAudio: url))
    }

    /// Записи, которые ещё не отправлены, по возрастанию имени.
    public static func pending(in dir: URL) -> [URL] {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: dir.path)) ?? []
        return names.filter { $0.hasSuffix(".m4a") }
            .map { dir.appendingPathComponent($0) }
            .filter { load(forAudio: $0) != nil }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    /// Проходит очередь один раз. Возвращает число отправленных и последнюю ошибку (если была):
    /// UI показывает её, а очередь остаётся на диске до следующего входа/запуска.
    @discardableResult
    public static func drain(dir: URL, api: KbApi) async -> (sent: Int, error: String?) {
        guard api.session.isLoggedIn else { return (0, "Нужно войти в базу знаний") }
        var sent = 0
        var lastError: String?
        for audio in pending(in: dir) {
            guard var pending = load(forAudio: audio) else { continue }
            guard FileManager.default.fileExists(atPath: audio.path) else {
                remove(audio: audio)
                continue
            }
            do {
                let meetingId: Int
                if let existing = pending.meetingId {
                    meetingId = existing
                } else {
                    meetingId = try await api.createMeeting(slug: pending.projectSlug,
                                                            title: pending.title,
                                                            date: pending.date).id
                    pending.meetingId = meetingId
                    save(pending, forAudio: audio)
                }
                let modelId = await api.defaultTranscriptionModel(slug: pending.projectSlug, meetingId: meetingId)
                // Подписанная ссылка и временный файл в хранилище живут недолго — на каждой попытке заново.
                let key = try await api.uploadAudio(file: audio)
                try await api.attachAudio(meetingId: meetingId, key: key, modelId: modelId)
                remove(audio: audio)
                sent += 1
            } catch is KbUnauthorizedError {
                lastError = "Нужно войти в базу знаний"
                break
            } catch {
                lastError = error.localizedDescription
                // Не зацикливаемся на одном файле: ошибка сети может быть временной.
                continue
            }
        }
        return (sent, lastError)
    }
}
