import Foundation

/// Снимок одного процесса в CoreAudio: кто сейчас держит микрофон и кто играет звук.
/// Аналог режима связи на Android (`MODE_IN_COMMUNICATION`): macOS такого режима не публикует,
/// но процессы с активным входом видны через CoreAudio (`kAudioProcessPropertyIsRunningInput`).
public struct AudioProcessSnapshot: Equatable, Codable {
    public var pid: Int32
    public var bundleID: String?
    public var appName: String?
    public var isRunningInput: Bool
    public var isRunningOutput: Bool

    public init(pid: Int32, bundleID: String?, appName: String?, isRunningInput: Bool, isRunningOutput: Bool) {
        self.pid = pid
        self.bundleID = bundleID
        self.appName = appName
        self.isRunningInput = isRunningInput
        self.isRunningOutput = isRunningOutput
    }
}

/// Найденный созвон: приложение и его процессы (PID — для захвата системного звука по процессу).
public struct CallCandidate: Equatable {
    public var bundleID: String?
    public var appName: String?
    public var pids: [Int32]

    public init(bundleID: String?, appName: String?, pids: [Int32]) {
        self.bundleID = bundleID
        self.appName = appName
        self.pids = pids
    }

    public var displayName: String {
        appName ?? bundleID ?? "неизвестное приложение"
    }
}

/// Известные приложения созвонов и браузеры, где созвон идёт в веб-версии.
/// Для браузеров дополнительно требуем активный микрофон (открытый браузер сам по себе — не созвон).
public enum MeetingApps {
    public static let knownBundleIDs: Set<String> = [
        "us.zoom.xos",                       // Zoom
        "ru.yandex.telemost",                // Телемост
        "ru.yandex.desktop.telemost",        // Телемост для macOS (фактический bundle ID)
        "com.microsoft.teams",               // Microsoft Teams
        "com.microsoft.teams2",
        "com.tinyspeck.slackmacgap",         // Slack
        "com.hnc.Discord",                   // Discord
        "ru.keepcoder.Telegram",             // Telegram для macOS
        "com.apple.FaceTime",                // FaceTime
        "com.google.Chrome",                 // Google Meet и т.п. в Chrome
        "com.google.Chrome.beta",
        "com.google.Chrome.dev",
        "org.mozilla.firefox",               // созвоны в Firefox
        "company.thebrowser.Browser",        // Arc
        "ru.yandex.desktopbrowser",          // Яндекс Браузер (Телемост в вебе)
        "com.apple.Safari",                  // веб-созвоны в Safari
        "com.microsoft.edgemac",             // Edge
        "com.brave.Browser",
        "zoom.us",                           // запасные написания
        "us.zoom.ZoomVOL",
        "com.webex.meetingmanager",          // Webex
        "com.cisco.webexapp",
        "com.skype.skype",
    ]

    public static let browserBundleIDs: Set<String> = [
        "com.google.Chrome", "com.google.Chrome.beta", "com.google.Chrome.dev",
        "org.mozilla.firefox", "ru.yandex.desktopbrowser", "com.apple.Safari",
        "com.microsoft.edgemac", "company.thebrowser.Browser", "com.brave.Browser",
        "com.operasoftware.Opera",
    ]
}

/// Чистые правила «идёт созвон» по снимку процессов — покрыты тестами, не зависят от CoreAudio.
public enum CallDetection {
    /// Подозрительные на созвон процессы:
    /// - известное приложение созвона с активным микрофоном или выводом звука;
    /// - браузер только с активным микрофоном;
    /// - любое другое приложение с активным микрофоном — лишь если пользователь это разрешил
    ///   (иначе диктофон и голосовой ввод будут дёргать подсказку зря).
    /// Свои процессы (наше приложение) исключаются всегда.
    public static func candidates(snapshots: [AudioProcessSnapshot],
                                  ownPID: Int32,
                                  includeUnknownWithMic: Bool) -> [CallCandidate] {
        var byBundle: [String: CallCandidate] = [:]
        var unknownPIDs: [Int32] = []

        for process in snapshots where process.pid != ownPID {
            guard let bundleID = process.bundleID else {
                if process.isRunningInput && includeUnknownWithMic {
                    unknownPIDs.append(process.pid)
                }
                continue
            }
            let isBrowser = MeetingApps.browserBundleIDs.contains(bundleID)
            let isKnown = MeetingApps.knownBundleIDs.contains(bundleID)
            let suspicious: Bool
            if isBrowser {
                suspicious = process.isRunningInput
            } else if isKnown {
                suspicious = process.isRunningInput || process.isRunningOutput
            } else {
                suspicious = includeUnknownWithMic && process.isRunningInput
            }
            guard suspicious else { continue }

            let key = bundleID
            if var existing = byBundle[key] {
                existing.pids.append(process.pid)
                byBundle[key] = existing
            } else {
                byBundle[key] = CallCandidate(bundleID: bundleID, appName: process.appName, pids: [process.pid])
            }
        }

        var result = Array(byBundle.values).sorted { $0.displayName < $1.displayName }
        if !unknownPIDs.isEmpty {
            result.append(CallCandidate(bundleID: nil, appName: nil, pids: unknownPIDs))
        }
        return result
    }

    /// Кандидаты для подсказки: то же, но только процессы с активным микрофоном считаются
    /// «разговором» для автоостановки — вывод звука у известного приложения может быть и музыкой.
    public static func isTalking(snapshots: [AudioProcessSnapshot], ownPID: Int32,
                                 candidate: CallCandidate) -> Bool {
        snapshots.contains { process in
            process.pid != ownPID && candidate.pids.contains(process.pid) && process.isRunningInput
        }
    }
}

/// Состояние отслеживания созвона во времени: когда подсказать и когда остановить запись,
/// начатую по подсказке. Чистая логика поверх снимков — покрыта тестами.
public struct CallSessionTracker {
    /// Сколько нет кандидата, прежде чем считать созвон оконченным (пауза на переподключение).
    public var endGraceSeconds: TimeInterval = 10
    /// Сколько нет активного разговора, прежде чем автоостанавливать запись.
    public var stopGraceSeconds: TimeInterval = 5

    private var promptShownForKey: String?
    private var noCandidateSince: Date?
    private var silentSince: Date?

    public init() {}

    public enum Event: Equatable {
        /// Показать подсказку «Идёт созвон — записать?» для кандидата.
        case prompt(CallCandidate)
        /// Кандидат исчез достаточно давно — можно забыть показанную подсказку.
        case finished
        /// Разговора нет достаточно давно — остановить запись, начатую по подсказке.
        case stopRecording
    }

    private func key(_ candidate: CallCandidate) -> String {
        (candidate.bundleID ?? "unknown") + ":" + candidate.pids.map(String.init).sorted().joined(separator: ",")
    }

    /// Один опрос снимков. `recordingFromPrompt` — запись, начатая по подсказке (только её автоостанавливаем).
    public mutating func tick(candidates: [CallCandidate], talking: Bool,
                              recordingFromPrompt: Bool, now: Date) -> Event? {
        guard let candidate = candidates.first else {
            if noCandidateSince == nil { noCandidateSince = now }
            silentSince = nil
            if promptShownForKey != nil, let since = noCandidateSince,
               now.timeIntervalSince(since) >= endGraceSeconds {
                promptShownForKey = nil
                noCandidateSince = nil
                return .finished
            }
            return nil
        }

        noCandidateSince = nil
        let candidateKey = key(candidate)

        if recordingFromPrompt {
            if talking {
                silentSince = nil
            } else {
                if silentSince == nil { silentSince = now }
                if let since = silentSince, now.timeIntervalSince(since) >= stopGraceSeconds {
                    silentSince = nil
                    return .stopRecording
                }
            }
        } else {
            silentSince = nil
        }

        if promptShownForKey != candidateKey {
            promptShownForKey = candidateKey
            return .prompt(candidate)
        }
        return nil
    }
}
