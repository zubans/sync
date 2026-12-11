import AppKit
import AVFoundation
import Foundation
import SwiftUI
import SyncRecorderCore

/// Состояние приложения: запись, отслеживание созвона, список записей, вход в KB и очередь отправки.
/// Логика — в `SyncRecorderCore`; здесь только состояние UI и связущее HTTP/CoreAudio с интерфейсом.
@MainActor
final class AppModel: ObservableObject {
    // Настройки (UserDefaults).
    @Published var folderPath: String {
        didSet { defaults.set(folderPath, forKey: Self.keyFolder); rebuildStore() }
    }
    @Published var promptOnCall: Bool {
        didSet { defaults.set(promptOnCall, forKey: Self.keyPrompt) }
    }
    @Published var autoStopOnCallEnd: Bool {
        didSet { defaults.set(autoStopOnCallEnd, forKey: Self.keyAutoStop) }
    }
    @Published var includeSystemAudio: Bool {
        didSet { defaults.set(includeSystemAudio, forKey: Self.keySystem) }
    }
    @Published var includeUnknownWithMic: Bool {
        didSet { defaults.set(includeUnknownWithMic, forKey: Self.keyUnknown) }
    }
    @Published var systemSourceRaw: String {
        didSet { defaults.set(systemSourceRaw, forKey: Self.keySource) }
    }

    var systemSource: SystemAudioSource {
        systemSourceRaw == "screenCaptureKit" ? .screenCaptureKit : .coreAudioTap
    }

    // Состояние.
    @Published var isRecording = false
    @Published var recordingStartedAt: Date?
    @Published var recordingTitle = ""
    @Published var detectedCandidate: CallCandidate?
    @Published var recordings: [Recording] = []
    @Published var projects: [KbProject] = []
    @Published var selectedProjectSlug: String?
    @Published var kbUserText = ""
    @Published var baseUrlText = ""
    @Published var message: String?
    @Published var messageIsError = false
    /// Запись, по которой открыто окно «Куда сохранить?» (после остановки — сразу она).
    @Published var saveRecording: Recording?
    @Published var isBusy = false
    @Published var micPermissionText = ""

    private let defaults: UserDefaults
    private let session: KbSession
    private let api: KbApi
    private(set) var store: RecordingStore
    private let engine: RecorderEngine
    private var tracker = CallSessionTracker()
    private var recordingFromPrompt = false
    private var watcherTask: Task<Void, Never>?
    private var draining = false

    private static let keyFolder = "recordings.folder"
    private static let keyPrompt = "recordings.promptOnCall"
    private static let keyAutoStop = "recordings.autoStopOnCallEnd"
    private static let keySystem = "recordings.includeSystemAudio"
    private static let keyUnknown = "recordings.includeUnknownWithMic"
    private static let keySource = "recordings.systemSource"

    var uploadsDir: URL { MeetingUploads.defaultDir() }

    init() {
        let defaults = UserDefaults.standard
        let session = KbSession()
        self.defaults = defaults
        self.session = session
        api = KbApi(session: session)
        store = RecordingStore(folder: URL(fileURLWithPath: defaults.string(forKey: Self.keyFolder) ?? RecordingStore.defaultFolder().path, isDirectory: true))
        engine = RecorderEngine(store: store)

        folderPath = store.folder.path
        promptOnCall = defaults.object(forKey: Self.keyPrompt) == nil ? true : defaults.bool(forKey: Self.keyPrompt)
        autoStopOnCallEnd = defaults.object(forKey: Self.keyAutoStop) == nil ? true : defaults.bool(forKey: Self.keyAutoStop)
        includeSystemAudio = defaults.object(forKey: Self.keySystem) == nil ? true : defaults.bool(forKey: Self.keySystem)
        includeUnknownWithMic = defaults.bool(forKey: Self.keyUnknown)
        systemSourceRaw = defaults.string(forKey: Self.keySource) ?? "coreAudioTap"

        kbUserText = session.user ?? ""
        baseUrlText = session.baseUrl
        selectedProjectSlug = session.projectSlug
        // Процесс умер посреди записи — доводим такие записи до неразобранных.
        store.recoverInterrupted(audioMaxMinutes: session.audioMaxMinutes)
        refreshRecordings()
        refreshMicPermissionText()
        startWatcher()
        if session.isLoggedIn {
            Task { await refreshProjects(); await drainUploads() }
        }
    }

    private func rebuildStore() {
        store = RecordingStore(folder: URL(fileURLWithPath: folderPath, isDirectory: true))
        refreshRecordings()
    }

    // MARK: - Запись

    func startRecording(fromPrompt: Bool) {
        guard !engine.isRecording else { return }
        Task {
            await requestMicIfNeeded()
            guard AVCaptureDevice.authorizationStatus(for: .audio) == .authorized else {
                showMessage("Нет разрешения на микрофон. Разрешите его в «Настройки → Конфиденциальность и безопасность → Микрофон» для «пИсалки».", isError: true)
                refreshMicPermissionText()
                return
            }
            var configuration = RecorderEngine.Configuration()
            configuration.includeMicrophone = true
            configuration.includeSystemAudio = includeSystemAudio
            configuration.systemSource = systemSource
            configuration.candidate = detectedCandidate
            configuration.globalSystemAudioWhenNoCandidate = true
            do {
                // engine не Sendable — работаем на главном акторе, запись файлов фоновая внутри рекордеров.
                let recording = try engine.start(configuration: configuration)
                isRecording = true
                recordingFromPrompt = fromPrompt
                recordingStartedAt = recording.startedAt
                recordingTitle = recording.title
                if !recording.systemAudioAvailable && includeSystemAudio {
                    showMessage("Системный звук подключить не удалось — пишется только микрофон. В настройках можно выбрать другой источник системного звука.", isError: true)
                } else {
                    showMessage("Идёт запись: \(recording.title)")
                }
            } catch {
                showMessage(error.localizedDescription, isError: true)
            }
        }
    }

    func stopRecording() {
        guard engine.isRecording, !isBusy else { return }
        isBusy = true
        let engine = self.engine
        let maxMinutes = session.audioMaxMinutes
        // Сведение и экспорт m4a — секунды на длинных записях: уходим с главного потока.
        Task.detached(priority: .userInitiated) { [engine] in
            let result = Result { try engine.stop(audioMaxMinutes: maxMinutes) }
            await MainActor.run { [weak self] in
                guard let self else { return }
                self.isBusy = false
                self.isRecording = false
                self.recordingStartedAt = nil
                self.recordingFromPrompt = false
                switch result {
                case .success(let finished):
                    self.refreshRecordings()
                    self.saveRecording = finished
                    if finished.systemAudioSilent {
                        self.showMessage("Запись готова, но голосов собеседников в ней нет: системный захват отдал тишину. Попробуйте в настройках источник «Запись экрана».", isError: true)
                    } else if !finished.systemAudioAvailable && self.includeSystemAudio {
                        self.showMessage("Запись готова (только микрофон).", isError: true)
                    } else {
                        self.showMessage("Запись готова: выберите, куда её сохранить.")
                    }
                case .failure(let error):
                    self.refreshRecordings()
                    self.showMessage(error.localizedDescription, isError: true)
                }
            }
        }
    }

    // MARK: - Действия с записями (аналог SaveRecordingActivity на Android)

    func keepRecording(_ recording: Recording, title: String) {
        store.keep(id: recording.id, title: title)
        refreshRecordings()
        saveRecording = nil
        showMessage("Сохранено в папку «\(store.folder.lastPathComponent)»")
    }

    func sendRecording(_ recording: Recording, title: String, projectSlug: String) {
        session.projectSlug = projectSlug
        selectedProjectSlug = projectSlug
        _ = store.sendToProject(id: recording.id, projectSlug: projectSlug, title: title, uploadsDir: uploadsDir)
        refreshRecordings()
        saveRecording = nil
        showMessage("Отправляю в проект KB…")
        Task { await drainUploads() }
    }

    func deleteRecording(_ recording: Recording) {
        store.delete(id: recording.id)
        refreshRecordings()
        if saveRecording?.id == recording.id { saveRecording = nil }
        showMessage("Запись удалена")
    }

    func listen(_ recording: Recording) {
        guard let part = store.parts(id: recording.id).first else {
            showMessage("Файл записи не найден", isError: true)
            return
        }
        NSWorkspace.shared.open(part)
    }

    func openSaveSheet(for recording: Recording) {
        saveRecording = recording
        Task { await refreshProjects() }
    }

    func refreshRecordings() {
        recordings = store.unsorted()
    }

    // MARK: - Отслеживание созвона

    private func startWatcher() {
        watcherTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                self.pollCall()
                try? await Task.sleep(nanoseconds: 2_000_000_000)
            }
        }
    }

    private func pollCall() {
        let snapshots = AudioProcesses.snapshots()
        let ownPID = ProcessInfo.processInfo.processIdentifier
        let candidates = CallDetection.candidates(snapshots: snapshots, ownPID: ownPID,
                                                  includeUnknownWithMic: includeUnknownWithMic)
        if let first = candidates.first {
            detectedCandidate = first
        }
        let talking = candidates.first.map {
            CallDetection.isTalking(snapshots: snapshots, ownPID: ownPID, candidate: $0)
        } ?? false
        let fromPrompt = isRecording && recordingFromPrompt && autoStopOnCallEnd
        switch tracker.tick(candidates: candidates, talking: talking,
                            recordingFromPrompt: fromPrompt, now: Date()) {
        case .prompt(let candidate):
            if promptOnCall && !isRecording {
                detectedCandidate = candidate
                showMessage("Похоже, идёт созвон (\(candidate.displayName)) — можно записать.")
            }
        case .stopRecording:
            if isRecording {
                showMessage("Созвон закончился — останавливаю запись.")
                stopRecording()
            }
        case .finished:
            detectedCandidate = nil
        case nil:
            break
        }
        if candidates.isEmpty && !isRecording {
            // Кандидатов нет дольше грации трекера — баннер снимется событием finished выше;
            // здесь не трогаем, чтобы не дёргать UI каждые 2 секунды.
        }
    }

    // MARK: - KB

    var isLoggedIn: Bool { session.isLoggedIn }

    func login(username: String, password: String) {
        Task {
            isBusy = true
            defer { isBusy = false }
            do {
                session.baseUrl = baseUrlText
                try await api.login(username: username, password: password)
                kbUserText = session.user ?? ""
                showMessage("Вы вошли в KB как \(kbUserText)")
                await refreshProjects()
                await drainUploads()
            } catch {
                showMessage(error.localizedDescription, isError: true)
            }
        }
    }

    func logout() {
        Task {
            await api.logout()
            kbUserText = ""
            projects = []
            showMessage("Вы вышли из KB")
        }
    }

    func refreshProjects() async {
        guard session.isLoggedIn else { projects = []; return }
        do {
            projects = try await api.projects()
            if selectedProjectSlug == nil || !projects.contains(where: { $0.slug == selectedProjectSlug }) {
                selectedProjectSlug = session.projectSlug ?? projects.first?.slug
            }
        } catch {
            projects = []
            if saveRecording != nil {
                showMessage("Проекты KB загрузить не удалось: \(error.localizedDescription)", isError: true)
            }
        }
    }

    func drainUploads() async {
        guard !draining else { return }
        draining = true
        defer { draining = false }
        let pendingBefore = MeetingUploads.pending(in: uploadsDir).count
        guard pendingBefore > 0 else { return }
        let result = await MeetingUploads.drain(dir: uploadsDir, api: api)
        if result.sent > 0 {
            showMessage("Отправлено в KB записей: \(result.sent)")
        }
        if let error = result.error {
            showMessage("Отправка в KB: \(error) — записи останутся в очереди и уйдут после входа.", isError: true)
        }
        refreshRecordings()
    }

    func applyBaseUrl() {
        session.baseUrl = baseUrlText
    }

    // MARK: - Разрешения и проверка tap-а

    func refreshMicPermissionText() {
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized: micPermissionText = "Микрофон: разрешён"
        case .notDetermined: micPermissionText = "Микрофон: разрешение ещё не запрашивалось"
        case .denied: micPermissionText = "Микрофон: запрещён (включите в настройках macOS для «пИсалки»)"
        case .restricted: micPermissionText = "Микрофон: ограничен политикой"
        @unknown default: micPermissionText = "Микрофон: статус неизвестен"
        }
    }

    func requestMicIfNeeded() async {
        await requestMic()
        refreshMicPermissionText()
    }

    private func requestMic() async {
        guard AVCaptureDevice.authorizationStatus(for: .audio) == .notDetermined else { return }
        _ = await AVCaptureDevice.requestAccess(for: .audio)
    }

    /// Быстрая проверка доступности системного звука без записи разговора:
    /// для tap-а создаёт и тут же убирает tap; для ScreenCaptureKit честно говорит, что спросит разрешение при записи.
    func verifySystemAudio() {
        switch systemSource {
        case .coreAudioTap:
            let mode = detectedCandidate.flatMap { candidate -> SystemTapMode? in
                candidate.bundleID.map { SystemTapMode.bundleIDs([$0]) }
            } ?? .globalExcludingSelf
            switch SystemTapRecorder.verifyAvailable(mode: mode) {
            case .success:
                showMessage("Захват системного звука (Core Audio Tap) доступен. Учтите: tap отдаёт звук только после разрешения на микрофон у приложения.")
            case .failure(let error):
                showMessage("Захват системного звука недоступен: \(error.localizedDescription)", isError: true)
            }
        case .screenCaptureKit:
            showMessage("Источник «Запись экрана»: разрешение macOS спросит при первой записи с этим источником (Настройки → Конфиденциальность → Запись экрана).")
        }
    }

    func chooseFolder() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.allowsMultipleSelection = false
        panel.directoryURL = URL(fileURLWithPath: folderPath, isDirectory: true)
        panel.prompt = "Выбрать"
        if panel.runModal() == .OK, let url = panel.url {
            folderPath = url.path
            showMessage("Папка записей: \(url.path)")
        }
    }

    func showMessage(_ text: String, isError: Bool = false) {
        message = text
        messageIsError = isError
    }
}
