import Foundation

/// Что записывали — от этого зависят источник звука и название по умолчанию.
/// Аналог `RecordingSource` на Android; телефонного звонка на macOS нет.
public enum RecordingSource: String, Codable {
    /// Живая встреча или ручная запись: только микрофон (системный звук может добавляться отдельно).
    case mic = "MIC"
    /// Созвон в другом приложении (Телемост, Zoom и т.п.): микрофон + голоса собеседников.
    case call = "CALL"

    public var label: String {
        switch self {
        case .mic: return "Встреча"
        case .call: return "Созвон"
        }
    }
}

/// Запись на диске. Пока владелец не решил, что с ней делать, она «не разобрана» (`unsorted`);
/// сохранение в папку или отправка в проект папку записи удаляют. Аналог `Recording` на Android.
public struct Recording: Codable, Identifiable, Equatable {
    public static let statusRecording = "recording"
    public static let statusUnsorted = "unsorted"

    public var id: String
    public var source: RecordingSource
    /// Начало записи.
    public var startedAt: Date
    public var title: String
    /// recording | unsorted
    public var status: String = Recording.statusRecording
    public var durationMs: Int = 0
    /// Приложение созвона, рядом с которым началась запись (bundle ID), если определено.
    public var detectedBundleID: String?
    /// Удалось ли подключить захват системного звука (голоса собеседников).
    public var systemAudioAvailable: Bool = false
    /// Источник подключился, но отдал тишину (на части macOS tap молчит без нужного разрешения) —
    /// в записи голосов собеседников фактически нет, об этом честно предупреждаем.
    public var systemAudioSilent: Bool = false
    /// Хост-время (нс) первого буфера каждого источника — для сдвига при сведении.
    public var micStartNs: UInt64?
    public var systemStartNs: UInt64?

    public init(id: String, source: RecordingSource, startedAt: Date, title: String,
                status: String = Recording.statusRecording) {
        self.id = id
        self.source = source
        self.startedAt = startedAt
        self.title = title
        self.status = status
    }
}

/// Встреча, ждущая отправки в KB. Лежит рядом с аудио (`<имя>.json`) и переживает перезапуск —
/// как `PendingMeeting` на Android.
public struct PendingMeeting: Codable, Equatable {
    public var projectSlug: String
    public var title: String
    /// YYYY-MM-DD
    public var date: String
    /// Встреча уже создана в KB — при повторной попытке не создавать вторую.
    public var meetingId: Int?

    public init(projectSlug: String, title: String, date: String, meetingId: Int? = nil) {
        self.projectSlug = projectSlug
        self.title = title
        self.date = date
        self.meetingId = meetingId
    }
}

/// Общая частота записи: микрофон и системный звук сводятся к ней (как 48 кГц на Android).
public enum RecorderFormat {
    public static let sampleRate: Double = 48_000
}

public extension Date {
    /// Дата в формате KB для встречи (локальный календарный день начала записи).
    var kbDateString: String {
        let formatter = DateFormatter()
        formatter.calendar = Calendar(identifier: .gregorian)
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "yyyy-MM-dd"
        return formatter.string(from: self)
    }
}
