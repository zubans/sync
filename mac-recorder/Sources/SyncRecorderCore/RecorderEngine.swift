import Foundation

/// Откуда брать системный звук (голоса собеседников) — настраивается пользователем.
public enum SystemAudioSource {
    /// Core Audio Process Tap по процессам приложения созвона (macOS 14.2+).
    case coreAudioTap
    /// ScreenCaptureKit: звук всего дисплея, нужно разрешение «Запись экрана».
    /// Запасной путь для macOS, где tap отдаёт тишину.
    case screenCaptureKit
}

/// Координирует микрофон и системный звук: пишет два CAF-потока, при остановке сводит их в m4a.
/// Системный звук — опция: если источник не создался, запись всё равно идёт только с микрофона,
/// а в метаданных честно помечена `systemAudioAvailable = false`; подключился, но отдал тишину —
/// `systemAudioSilent = true`.
public final class RecorderEngine: @unchecked Sendable {
    // Доступ к рекордерам сериализован флагами AppModel (isBusy/isRecording): старт — на главном
    // акторе, остановка и сведение — в detached-задаче, но одновременно они не вызываются.

    public struct Configuration {
        /// Писать микрофон. Выключение — запись только голосов собеседников (спорно, но допустимо).
        public var includeMicrophone: Bool = true
        /// Подключать системный звук (голоса собеседников из приложения созвона).
        public var includeSystemAudio: Bool = true
        /// Кандидат созвона на момент старта: по его процессам строится tap.
        public var candidate: CallCandidate?
        /// Нет кандидата (ручная запись): захватывать весь системный звук, кроме нашего процесса.
        public var globalSystemAudioWhenNoCandidate: Bool = true
        /// Источник системного звука.
        public var systemSource: SystemAudioSource = .coreAudioTap

        public init() {}
    }

    private let store: RecordingStore
    private var mic: MicRecorder?
    private var system: SystemTapRecorder?
    private var systemScreen: ScreenCaptureSystemRecorder?

    private var systemStartedHostNs: UInt64? {
        system?.startedHostNs ?? systemScreen?.startedHostNs
    }
    public private(set) var recording: Recording?

    public init(store: RecordingStore) {
        self.store = store
    }

    public var isRecording: Bool { recording != nil }

    /// Начинает запись и возвращает созданную мета-запись.
    @discardableResult
    public func start(configuration: Configuration = Configuration()) throws -> Recording {
        precondition(!isRecording, "Запись уже идёт")
        let source: RecordingSource = configuration.candidate != nil ? .call : .mic
        var created = store.create(source: source, detectedBundleID: configuration.candidate?.bundleID)
        recording = created

        if configuration.includeMicrophone {
            let recorder = MicRecorder(fileURL: store.micURL(id: created.id))
            do {
                try recorder.start()
                mic = recorder
            } catch {
                // Без микрофона продолжать нет смысла: системный звук сам по себе — редкий сценарий,
                // а вот молча писать пустоту нельзя.
                try? FileManager.default.removeItem(at: store.dir(id: created.id))
                recording = nil
                throw error
            }
        }

        if configuration.includeSystemAudio {
            switch configuration.systemSource {
            case .coreAudioTap:
                let recorder = SystemTapRecorder(fileURL: store.systemURL(id: created.id))
                if let mode = systemMode(configuration: configuration) {
                    do {
                        try recorder.start(mode: mode)
                        system = recorder
                        created.systemAudioAvailable = true
                    } catch {
                        created.systemAudioAvailable = false
                    }
                }
            case .screenCaptureKit:
                let recorder = ScreenCaptureSystemRecorder(fileURL: store.systemURL(id: created.id))
                do {
                    try recorder.start()
                    systemScreen = recorder
                    created.systemAudioAvailable = true
                } catch {
                    created.systemAudioAvailable = false
                }
            }
        }

        created.micStartNs = mic?.startedHostNs
        created.systemStartNs = systemStartedHostNs
        store.save(created)
        recording = created
        return created
    }

    private func systemMode(configuration: Configuration) -> SystemTapMode? {
        if let candidate = configuration.candidate {
            if let bundleID = candidate.bundleID {
                return .bundleIDs([bundleID])
            }
            let ids = AudioProcesses.objectIDs(forPIDs: candidate.pids)
            return ids.isEmpty ? nil : .processes(ids)
        }
        return configuration.globalSystemAudioWhenNoCandidate ? .globalExcludingSelf : nil
    }

    /// Останавливает источники, сводит CAF в m4a-части и помечает запись неразобранной.
    /// - Returns: обновлённая запись; окно «Куда сохранить?» показывается по ней.
    @discardableResult
    public func stop(audioMaxMinutes: Int) throws -> Recording {
        guard var current = recording else { throw AudioFinalizerError.noAudio }
        // Стартовое хост-время могло появиться уже после сохранения на старте — снимок до остановки.
        current.micStartNs = mic?.startedHostNs ?? current.micStartNs
        current.systemStartNs = systemStartedHostNs ?? current.systemStartNs
        mic?.stop()
        system?.stop()
        systemScreen?.stop()
        mic = nil
        system = nil
        systemScreen = nil
        // Подключился, но отдал тишину — отметим: голосов собеседников в записи нет.
        if current.systemAudioAvailable {
            current.systemAudioSilent = AudioLevels.peak(of: store.systemURL(id: current.id)) == 0
        }
        recording = nil

        let directory = store.dir(id: current.id)
        do {
            let finalized = try AudioFinalizer.finalize(
                directory: directory,
                micURL: store.micURL(id: current.id),
                systemURL: store.systemURL(id: current.id),
                micStartNs: current.micStartNs,
                systemStartNs: current.systemStartNs,
                segmentSeconds: MeetingPlan.segmentSeconds(audioMaxMinutes: audioMaxMinutes)
            )
            // SYNC_RECORDER_KEEP_CAF=1 — диагностика: оставить исходные потоки рядом с m4a.
            if ProcessInfo.processInfo.environment["SYNC_RECORDER_KEEP_CAF"] == nil {
                try? FileManager.default.removeItem(at: store.micURL(id: current.id))
                try? FileManager.default.removeItem(at: store.systemURL(id: current.id))
            }
            current.durationMs = finalized.durationMs
            current.status = Recording.statusUnsorted
            store.save(current)
            return current
        } catch {
            // Звука нет совсем: папку не оставляем мусором.
            store.delete(id: current.id)
            throw error
        }
    }
}
