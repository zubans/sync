import Foundation

/// Правила записи встречи — те же, что на Android (`MeetingPlan`):
/// KB отклоняет запись длиннее `audioMaxMinutes`, поэтому длинная встреча
/// пишется частями, а каждая часть уходит отдельной встречей.
public enum MeetingPlan {
    /// Длина одной части: лимит KB минус полминуты запаса на неточность длительности у кодека.
    public static func segmentSeconds(audioMaxMinutes: Int) -> Int {
        max(audioMaxMinutes, 1) * 60 - 30
    }

    private static let titleFormatter: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateFormat = "dd.MM HH:mm"
        return formatter
    }()

    /// Название записи по умолчанию: «Встреча 10.10 14:30», «Созвон …».
    public static func title(source: RecordingSource, startedAt: Date) -> String {
        source.label + " " + titleFormatter.string(from: startedAt)
    }

    /// Название встречи в KB для части записи: у второй и следующих — «… · часть 2».
    public static func partTitle(_ title: String, part: Int) -> String {
        part > 1 ? title + " · часть \(part)" : title
    }

    /// Имя файла части в папке записей: «Название.m4a», дальше — «Название · часть 2.m4a».
    public static func partFileName(_ title: String, part: Int) -> String {
        let clean = sanitizeFileName(title)
        return part > 1 ? "\(clean) · часть \(part).m4a" : "\(clean).m4a"
    }

    /// Название не должно ломать путь: убираем запрещённые символы и ведем себя как Finder
    /// при коллизии — суффикс добавляет вызывающий код.
    public static func sanitizeFileName(_ name: String) -> String {
        let forbidden = CharacterSet(charactersIn: "/:\\?%*|\"<>")
        let replaced = name.components(separatedBy: forbidden).joined(separator: " ")
        let cleaned = replaced.split(whereSeparator: { $0.isWhitespace }).joined(separator: " ")
        return cleaned.isEmpty ? "Запись" : cleaned
    }

    /// «07:05» или «1:02:03».
    public static func duration(_ milliseconds: Int) -> String {
        let seconds = milliseconds / 1000
        let h = seconds / 3600
        let m = seconds % 3600 / 60
        let s = seconds % 60
        return h > 0 ? String(format: "%d:%02d:%02d", h, m, s) : String(format: "%02d:%02d", m, s)
    }
}

/// Сводка звука: голоса собеседников подмешиваются к микрофону, с отсечением по [-1; 1],
/// как `AudioMix` на Android (там границы int16).
public enum AudioMix {
    public static func mix(base: UnsafeMutablePointer<Float>, count: Int,
                           extra: UnsafePointer<Float>, extraCount: Int) {
        for i in 0..<min(count, extraCount) {
            base[i] = min(1, max(-1, base[i] + extra[i]))
        }
    }

    /// Задержка (в отсчётах общей частоты) более позднего источника относительно раннего:
    /// старт микрофона и системного звука фиксируются по хост-времени, разница — сдвиг при сведении.
    public static func delaySamples(earlyStartNs: UInt64, lateStartNs: UInt64, sampleRate: Double) -> Int {
        guard lateStartNs > earlyStartNs else { return 0 }
        return Int((Double(lateStartNs - earlyStartNs) / 1_000_000_000.0) * sampleRate)
    }
}
