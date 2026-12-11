import SwiftUI
import SyncRecorderCore

/// Главное окно: запись, неразобранные записи, настройки. Меню-бар — быстрый старт/стоп.
struct MainView: View {
    @ObservedObject var model: AppModel
    @State private var tab = 0

    var body: some View {
        TabView(selection: $tab) {
            RecordTab(model: model)
                .tabItem { Label("Запись", systemImage: "mic.circle") }
                .tag(0)
            RecordingsTab(model: model)
                .tabItem { Label("Записи (\(model.recordings.count))", systemImage: "folder") }
                .tag(1)
            SettingsTab(model: model)
                .tabItem { Label("Настройки", systemImage: "gearshape") }
                .tag(2)
        }
        .frame(width: 680, height: 560)
        .toolbar {
            ToolbarItem(placement: .status) {
                if model.isRecording {
                    Label("Идёт запись", systemImage: "record.circle.fill")
                        .foregroundStyle(.red)
                }
            }
        }
        .safeAreaInset(edge: .bottom) {
            if let message = model.message {
                HStack(spacing: 8) {
                    Image(systemName: model.messageIsError ? "exclamationmark.triangle.fill" : "info.circle.fill")
                        .foregroundStyle(model.messageIsError ? .orange : .secondary)
                    Text(message)
                        .font(.callout)
                    Spacer()
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
                .background(.bar)
            }
        }
        .sheet(item: $model.saveRecording) { recording in
            SaveRecordingSheet(model: model, recording: recording)
        }
        .onAppear { model.refreshRecordings() }
    }
}

// MARK: - Вкладка «Запись»

private struct RecordTab: View {
    @ObservedObject var model: AppModel

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            if model.isRecording {
                HStack(spacing: 10) {
                    Image(systemName: "record.circle.fill").foregroundStyle(.red).font(.title)
                    VStack(alignment: .leading) {
                        Text("Идёт запись").font(.title2.bold())
                        Text(model.recordingTitle).foregroundStyle(.secondary)
                    }
                    Spacer()
                    if let started = model.recordingStartedAt {
                        TimelineView(.periodic(from: .now, by: 1)) { context in
                            Text(MeetingPlan.duration(Int(context.date.timeIntervalSince(started) * 1000)))
                                .font(.title3.monospacedDigit())
                        }
                    }
                }
                Text("Микрофон и голоса собеседников пишутся отдельными потоками и сведутся при остановке.")
                    .foregroundStyle(.secondary)
                Button(role: .destructive) { model.stopRecording() } label: {
                    Label("Остановить и сохранить…", systemImage: "stop.circle.fill")
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.large)
                .disabled(model.isBusy)
            } else {
                VStack(alignment: .leading, spacing: 8) {
                    Text("Готово к записи").font(.title2.bold())
                    Text("Во время созвона в Телемосте, Zoom или другом приложении запись подхватит ваш голос и голоса собеседников. После остановки приложение спросит, куда сохранить запись.")
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }

                if let candidate = model.detectedCandidate {
                    HStack(spacing: 10) {
                        Image(systemName: "phone.waveform.fill").foregroundStyle(.green)
                        VStack(alignment: .leading) {
                            Text("Похоже, идёт созвон: \(candidate.displayName)").bold()
                            Text("Приложение держит микрофон. Запись начнётся по кнопке — сама она не включается.")
                                .font(.callout).foregroundStyle(.secondary)
                        }
                    }
                    .padding(12)
                    .background(Color.green.opacity(0.12), in: RoundedRectangle(cornerRadius: 10))
                }

                HStack {
                    Button {
                        model.startRecording(fromPrompt: model.detectedCandidate != nil)
                    } label: {
                        Label("Записать встречу", systemImage: "mic.fill")
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.large)

                    if model.detectedCandidate != nil {
                        Button("Записать созвон") { model.startRecording(fromPrompt: true) }
                    }
                }

                if !model.recordings.isEmpty {
                    Divider()
                    Text("Неразобранные записи: \(model.recordings.count) — разберите их во вкладке «Записи».")
                        .foregroundStyle(.secondary)
                }
            }
            Spacer()
        }
        .padding(20)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }
}

// MARK: - Вкладка «Записи»

private struct RecordingsTab: View {
    @ObservedObject var model: AppModel
    @State private var pendingDelete: Recording?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Записи ждут выбора места").font(.title3.bold())
            Text("Сюда попадают записи после остановки. «Сохранить в папку» кладёт их в \(model.folderPath), «В проект» отправляет в KB на расшифровку — как на Android.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)

            if model.recordings.isEmpty {
                ContentUnavailableView("Нет неразобранных записей", systemImage: "folder",
                                       description: Text("Остановленные записи появятся здесь, если окно сохранения было закрыто."))
            } else {
                List(model.recordings) { recording in
                    HStack(spacing: 12) {
                        Image(systemName: "waveform").font(.title3)
                        VStack(alignment: .leading) {
                            Text(recording.title).bold()
                            Text("\(recording.startedAt.formatted(date: .abbreviated, time: .shortened)) · \(MeetingPlan.duration(recording.durationMs))")
                                .font(.callout).foregroundStyle(.secondary)
                            if recording.systemAudioSilent {
                                Text("Голосов собеседников в записи нет (системный захват отдал тишину)")
                                    .font(.caption).foregroundStyle(.orange)
                            }
                        }
                        Spacer()
                        Button("Прослушать") { model.listen(recording) }
                        Button("Сохранить…") { model.openSaveSheet(for: recording) }
                            .buttonStyle(.borderedProminent)
                        Button(role: .destructive) { pendingDelete = recording } label: {
                            Image(systemName: "trash")
                        }
                        .buttonStyle(.borderless)
                        .help("Удалить запись")
                    }
                    .padding(.vertical, 4)
                }
            }
            Spacer()
        }
        .padding(20)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .confirmationDialog("Удалить запись безвозвратно?",
                            isPresented: Binding(get: { pendingDelete != nil },
                                                 set: { if !$0 { pendingDelete = nil } }),
                            presenting: pendingDelete) { recording in
            Button("Удалить", role: .destructive) { model.deleteRecording(recording) }
            Button("Отмена", role: .cancel) {}
        } message: { recording in
            Text("Запись «\(recording.title)» удалится с диска, вернуть её будет нельзя.")
        }
    }
}

// MARK: - Окно после записи (аналог SaveRecordingActivity на Android)

private struct SaveRecordingSheet: View {
    @ObservedObject var model: AppModel
    let recording: Recording

    @State private var title: String
    @State private var selectedProject: String?
    @State private var confirmDelete = false
    @Environment(\.dismiss) private var dismiss

    init(model: AppModel, recording: Recording) {
        self.model = model
        self.recording = recording
        _title = State(initialValue: recording.title)
        _selectedProject = State(initialValue: model.selectedProjectSlug)
    }

    private var partsCount: Int {
        model.store.parts(id: recording.id).count
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Куда сохранить запись?").font(.title2.bold())

            HStack {
                Text(MeetingPlan.duration(recording.durationMs)
                     + (partsCount > 1 ? " · \(partsCount) части — в KB уйдут отдельными встречами" : ""))
                    .foregroundStyle(.secondary)
                Spacer()
                Button("Прослушать") { model.listen(recording) }
            }

            if recording.systemAudioSilent {
                Label("Голосов собеседников в записи нет: системный захват отдал тишину. В настройках можно выбрать источник «Запись экрана».",
                      systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange)
            } else if !recording.systemAudioAvailable {
                Label("Системный звук подключить не удалось — в записи только ваш микрофон.",
                      systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange)
            }

            TextField("Название", text: $title)
                .textFieldStyle(.roundedBorder)

            if model.isLoggedIn {
                if model.projects.isEmpty {
                    Text("Загружаю проекты KB… или KB недоступна — запись можно сохранить в папку и отправить позже.")
                        .foregroundStyle(.secondary)
                } else {
                    Text("Проект KB").font(.headline)
                    List(model.projects, id: \.slug, selection: $selectedProject) { project in
                        Text(project.name).tag(Optional(project.slug))
                    }
                    .frame(height: 170)
                }
            } else {
                Text("Вы не вошли в KB — можно сохранить запись в папку, а в проект отправить позже из вкладки «Записи».")
                    .foregroundStyle(.secondary)
            }

            Text("Папка: \(model.folderPath)")
                .font(.callout).foregroundStyle(.secondary)

            HStack {
                Button(role: .destructive) { confirmDelete = true } label: {
                    Text("Не сохранять")
                }
                Spacer()
                Button("Сохранить в папку") {
                    model.keepRecording(recording, title: title)
                    dismiss()
                }
                if let selectedProject,
                   let project = model.projects.first(where: { $0.slug == selectedProject }) {
                    Button("Сохранить в «\(project.name)»") {
                        model.sendRecording(recording, title: title, projectSlug: selectedProject)
                        dismiss()
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(model.isBusy)
                }
            }
        }
        .padding(20)
        .frame(width: 520)
        .task {
            if selectedProject == nil {
                selectedProject = model.selectedProjectSlug
            }
            await model.refreshProjects()
            if selectedProject == nil {
                selectedProject = model.selectedProjectSlug ?? model.projects.first?.slug
            }
        }
        .confirmationDialog("Не сохранять запись?",
                            isPresented: $confirmDelete) {
            Button("Удалить", role: .destructive) {
                model.deleteRecording(recording)
                dismiss()
            }
            Button("Отмена", role: .cancel) {}
        } message: {
            Text("Запись удалится с диска, вернуть её будет нельзя.")
        }
    }
}

// MARK: - Вкладка «Настройки»

private struct SettingsTab: View {
    @ObservedObject var model: AppModel
    @State private var username = ""
    @State private var password = ""

    var body: some View {
        Form {
            Section("База знаний (KB)") {
                TextField("Адрес KB", text: $model.baseUrlText)
                    .onChange(of: model.baseUrlText) { model.applyBaseUrl() }
                if model.isLoggedIn {
                    LabeledContent("Вход", value: model.kbUserText)
                    Button("Выйти из KB") { model.logout() }
                } else {
                    TextField("Имя пользователя", text: $username)
                    SecureField("Пароль", text: $password)
                    Button("Войти") {
                        model.login(username: username, password: password)
                        password = ""
                    }
                    .disabled(username.isEmpty || password.isEmpty || model.isBusy)
                    Text("Пароль не сохраняется: приложение хранит только cookie-сессию KB, как Android-клиент.")
                        .font(.caption).foregroundStyle(.secondary)
                }
                if !model.projects.isEmpty {
                    Picker("Проект по умолчанию", selection: $model.selectedProjectSlug) {
                        Text("Не выбран").tag(String?.none)
                        ForEach(model.projects) { project in
                            Text(project.name).tag(Optional(project.slug))
                        }
                    }
                }
            }

            Section("Записи") {
                LabeledContent("Папка записей", value: model.folderPath)
                Button("Выбрать папку…") { model.chooseFolder() }
                Text("По умолчанию — «Документы/Записи разговоров». Неразобранные записи лежат там же в подпапках; сохранённые — файлами .m4a рядом.")
                    .font(.caption).foregroundStyle(.secondary)

                Toggle("Записывать системный звук (голоса собеседников)", isOn: $model.includeSystemAudio)
                Picker("Источник системного звука", selection: $model.systemSourceRaw) {
                    Text("Системный захват (Core Audio Tap)").tag("coreAudioTap")
                    Text("Запись экрана (ScreenCaptureKit)").tag("screenCaptureKit")
                }
                .pickerStyle(.radioGroup)
                Text(model.systemSourceRaw == "screenCaptureKit"
                     ? "Захватывает звук всего дисплея; разрешение «Запись экрана» выдаётся в настройках macOS один раз."
                     : "Захватывает только приложение созвона: в наушниках — чисто, при громкой связи микрофон дублирует собеседников.")
                    .font(.caption).foregroundStyle(.secondary)
            }

            Section("Подсказка при созвоне") {
                Toggle("Предлагать запись, когда приложение держит микрофон", isOn: $model.promptOnCall)
                Toggle("Останавливать запись, начатую по подсказке, когда созвон закончился", isOn: $model.autoStopOnCallEnd)
                Toggle("Подсказывать и для неизвестных приложений с активным микрофоном", isOn: $model.includeUnknownWithMic)
                Text("Известные приложения: Телемост, Zoom, Teams, Slack, Discord, Telegram, FaceTime, Webex и браузеры (для браузеров нужен активный микрофон). Сама запись без вашего нажатия не начинается никогда.")
                    .font(.caption).foregroundStyle(.secondary)
            }

            Section("Разрешения") {
                LabeledContent("Микрофон", value: model.micPermissionText.replacingOccurrences(of: "Микрофон: ", with: ""))
                HStack {
                    Button("Запросить микрофон") { Task { await model.requestMicIfNeeded() } }
                    Button("Проверить захват системного звука") { model.verifySystemAudio() }
                }
            }
        }
        .formStyle(.grouped)
        .padding(16)
    }
}
