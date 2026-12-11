import AppKit
import SwiftUI

/// Menu-bar приложение «пИсалка»: живёт в меню-баре, окно открывается по команде.
/// Как Android: подсказка при созвоне (не автостарт!), после остановки — окно выбора места.
@main
struct SyncRecorderApp: App {
    @StateObject private var model = AppModel()

    var body: some Scene {
        WindowGroup(id: "main") {
            MainView(model: model)
        }
        .windowResizability(.contentSize)
        .defaultSize(width: 680, height: 560)

        MenuBarExtra {
            MenuBarContent(model: model)
        } label: {
            Label(model.isRecording ? "Идёт запись" : "пИсалка",
                  systemImage: model.isRecording ? "record.circle.fill" : "mic.circle")
        }
        .menuBarExtraStyle(.menu)
    }
}

private struct MenuBarContent: View {
    @ObservedObject var model: AppModel
    @Environment(\.openWindow) private var openWindow

    private func openMainWindow() {
        NSApp.setActivationPolicy(.regular)
        NSApp.activate(ignoringOtherApps: true)
        openWindow(id: "main")
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            if model.isRecording {
                Text("Идёт запись: \(model.recordingTitle)").bold()
                Button("Остановить и сохранить…") { model.stopRecording() }
                    .disabled(model.isBusy)
            } else {
                if let candidate = model.detectedCandidate {
                    Text("Похоже, идёт созвон (\(candidate.displayName))").bold()
                    Button("Записать созвон") { model.startRecording(fromPrompt: true) }
                }
                Button("Записать встречу") { model.startRecording(fromPrompt: false) }
            }

            Divider()

            Button("Открыть окно") { openMainWindow() }
            if !model.recordings.isEmpty {
                Button("Разобрать записи (\(model.recordings.count))…") {
                    openMainWindow()
                    model.openSaveSheet(for: model.recordings[0])
                }
            }
            Button("Выйти") { NSApplication.shared.terminate(nil) }
                .keyboardShortcut("q")
        }
        .padding(6)
    }
}
