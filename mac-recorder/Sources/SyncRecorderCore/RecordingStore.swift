import Foundation

/// Хранилище записей, аналог `RecordingStore` на Android, но общая папка одна:
/// `Документы/Записи разговоров/` (настраивается пользователем).
///
/// Раскладка:
/// - идёт запись: `<папка>/<id>/meta.json`, `mic.caf`, `others.caf`;
/// - запись остановлена и сведена: там же `part-N.m4a`, статус `unsorted`;
/// - «Сохранить в папку» — части переезжают в `<папка>/<название>.m4a`, папка записи удаляется;
/// - «В проект» — части переезжают в очередь отправки (`MeetingUploads`), папка записи удаляется.
public final class RecordingStore {
    public let folder: URL

    public init(folder: URL) {
        self.folder = folder
    }

    /// Папка по умолчанию: «Документы/Записи разговоров».
    public static func defaultFolder() -> URL {
        let documents = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Documents")
        return documents.appendingPathComponent("Записи разговоров", isDirectory: true)
    }

    // MARK: - Пути

    public func dir(id: String) -> URL {
        folder.appendingPathComponent(id, isDirectory: true)
    }

    public func metaURL(id: String) -> URL {
        dir(id: id).appendingPathComponent("meta.json")
    }

    public func micURL(id: String) -> URL {
        dir(id: id).appendingPathComponent("mic.caf")
    }

    public func systemURL(id: String) -> URL {
        dir(id: id).appendingPathComponent("others.caf")
    }

    public func partURL(id: String, part: Int) -> URL {
        dir(id: id).appendingPathComponent("part-\(part).m4a")
    }

    private static let partPattern = try! NSRegularExpression(pattern: "^part-(\\d+)\\.m4a$")

    /// Готовые части записи по порядку.
    public func parts(id: String) -> [URL] {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: dir(id: id).path)) ?? []
        return names.compactMap { name -> (Int, URL)? in
            let range = NSRange(name.startIndex..., in: name)
            guard let match = Self.partPattern.firstMatch(in: name, range: range),
                  let numberRange = Range(match.range(at: 1), in: name),
                  let number = Int(name[numberRange]) else { return nil }
            return (number, dir(id: id).appendingPathComponent(name))
        }.sorted { $0.0 < $1.0 }.map { $0.1 }
    }

    // MARK: - Метаданные

    private var encoder: JSONEncoder {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        return encoder
    }

    private var decoder: JSONDecoder {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return decoder
    }

    public func ensureFolder() {
        try? FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    }

    @discardableResult
    public func create(source: RecordingSource, detectedBundleID: String? = nil) -> Recording {
        ensureFolder()
        let startedAt = Date()
        let stamp = Int(startedAt.timeIntervalSince1970 * 1000)
        let recording = Recording(id: "rec-\(stamp)", source: source, startedAt: startedAt,
                                  title: MeetingPlan.title(source: source, startedAt: startedAt),
                                  status: Recording.statusRecording)
        var withBundle = recording
        withBundle.detectedBundleID = detectedBundleID
        save(withBundle)
        return withBundle
    }

    public func save(_ recording: Recording) {
        let url = metaURL(id: recording.id)
        try? FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        if let data = try? encoder.encode(recording) {
            try? data.write(to: url, options: .atomic)
        }
    }

    public func load(id: String) -> Recording? {
        guard let data = try? Data(contentsOf: metaURL(id: id)) else { return nil }
        return try? decoder.decode(Recording.self, from: data)
    }

    /// Записи, ждущие решения, — новые сверху. Идущая запись (если приложение умерло посреди неё)
    /// видна как есть; `recoverInterrupted` переводит её в `unsorted`.
    public func list() -> [Recording] {
        ensureFolder()
        let names = (try? FileManager.default.contentsOfDirectory(atPath: folder.path)) ?? []
        return names.compactMap { load(id: $0) }.sorted { $0.startedAt > $1.startedAt }
    }

    /// Неразобранные записи (остановленные, ждут выбора места).
    public func unsorted() -> [Recording] {
        list().filter { $0.status == Recording.statusUnsorted }
    }

    // MARK: - Действия после остановки

    /// Отменить: запись удаляется безвозвратно.
    public func delete(id: String) {
        try? FileManager.default.removeItem(at: dir(id: id))
    }

    /// «Сохранить в папку»: части ложатся рядом с неразобранными как `<название>.m4a`
    /// (при коллизии — «… (2).m4a» и так далее), папка записи удаляется.
    /// - Returns: записанные файлы.
    @discardableResult
    public func keep(id: String, title: String) -> [URL] {
        guard let recording = load(id: id) else { return [] }
        let name = title.trimmingCharacters(in: .whitespaces).isEmpty ? recording.title : title
        let sourceParts = parts(id: id)
        var written: [URL] = []
        for (index, part) in sourceParts.enumerated() {
            var target = folder.appendingPathComponent(MeetingPlan.partFileName(name, part: index + 1))
            var suffix = 2
            while FileManager.default.fileExists(atPath: target.path) {
                let base = MeetingPlan.sanitizeFileName(name)
                let partSuffix = index + 1 > 1 ? " · часть \(index + 1)" : ""
                target = folder.appendingPathComponent("\(base)\(partSuffix) (\(suffix)).m4a")
                suffix += 1
            }
            do {
                try FileManager.default.moveItem(at: part, to: target)
                written.append(target)
            } catch {
                // Другая файловая система — копируем.
                if (try? FileManager.default.copyItem(at: part, to: target)) != nil {
                    written.append(target)
                }
            }
        }
        delete(id: id)
        return written
    }

    /// «В проект KB»: каждая часть становится встречей проекта и уходит в очередь отправки.
    /// Сама отправка — `MeetingUploads`; сюда передаётся её каталог.
    public func sendToProject(id: String, projectSlug: String, title: String, uploadsDir: URL) -> [URL] {
        guard let recording = load(id: id) else { return [] }
        let name = title.trimmingCharacters(in: .whitespaces).isEmpty ? recording.title : title
        try? FileManager.default.createDirectory(at: uploadsDir, withIntermediateDirectories: true)
        var moved: [URL] = []
        for (index, part) in parts(id: id).enumerated() {
            let target = uploadsDir.appendingPathComponent("meeting-\(id)-\(index + 1).m4a")
            do {
                try FileManager.default.moveItem(at: part, to: target)
            } catch {
                try? FileManager.default.copyItem(at: part, to: target)
                try? FileManager.default.removeItem(at: part)
            }
            let pending = PendingMeeting(projectSlug: projectSlug,
                                         title: MeetingPlan.partTitle(name, part: index + 1),
                                         date: recording.startedAt.kbDateString)
            MeetingUploads.save(pending, forAudio: target)
            moved.append(target)
        }
        delete(id: id)
        return moved
    }

    /// Процесс умер посреди записи: CAF-части читаемы, поэтому сводим их в m4a и переводим
    /// запись в неразобранную; если звука нет вовсе — папка удаляется. Вызывается при старте;
    /// длину части даёт лимит KB из сессии, по умолчанию 60 минут.
    public func recoverInterrupted(audioMaxMinutes: Int = 60) {
        for recording in list() where recording.status == Recording.statusRecording {
            if parts(id: recording.id).isEmpty {
                do {
                    let finalized = try AudioFinalizer.finalize(
                        directory: dir(id: recording.id),
                        micURL: micURL(id: recording.id),
                        systemURL: systemURL(id: recording.id),
                        micStartNs: recording.micStartNs,
                        systemStartNs: recording.systemStartNs,
                        segmentSeconds: MeetingPlan.segmentSeconds(audioMaxMinutes: audioMaxMinutes)
                    )
                    try? FileManager.default.removeItem(at: micURL(id: recording.id))
                    try? FileManager.default.removeItem(at: systemURL(id: recording.id))
                    var recovered = recording
                    recovered.durationMs = finalized.durationMs
                    recovered.status = Recording.statusUnsorted
                    save(recovered)
                    continue
                } catch {
                    delete(id: recording.id)
                    continue
                }
            }
            var recovered = recording
            recovered.status = Recording.statusUnsorted
            save(recovered)
        }
    }
}
