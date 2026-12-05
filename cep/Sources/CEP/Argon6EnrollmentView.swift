import AppKit
import CEPCore
import SwiftUI
import UniformTypeIdentifiers

struct Argon6EnrollmentView: View {
    @EnvironmentObject var model: AppModel
    let profileID: UUID
    @State private var busy = false
    @State private var message = ""

    var body: some View {
        Section("Сертификат устройства v6") {
            Text("Ключ создаётся в Secure Enclave и остаётся на этом Mac. Bundle получите от доверенного оператора CA.")
            Button("Создать публичный запрос по bundle…") { enroll() }
                .disabled(busy || model.isActive)
            Button("Импортировать ответ CA…") { install() }
                .disabled(busy || model.isActive)
            if !message.isEmpty { Text(message).foregroundStyle(.secondary) }
        }
    }
    private func selectFile() -> URL? {
        let panel = NSOpenPanel(); panel.allowedContentTypes = [.json]; panel.allowsMultipleSelection = false
        return panel.runModal() == .OK ? panel.url : nil
    }
    private func helper(action: String, input: URL) async throws -> Data {
        guard let broker = model.argon6Broker, let executable = Tool.argon6Platform.locate() else { throw Argon6Error("Помощник v6 или брокер недоступен") }
        let id = profileID.uuidString
        return try await Task.detached {
            let process = Process(); let output = Pipe(); let errors = Pipe()
            process.executableURL = URL(fileURLWithPath: executable)
            process.arguments = ["-action", action, "-socket", broker.path, "-key", id, "-input", input.path]
            process.standardOutput = output; process.standardError = errors
            try process.run()
            let data = output.fileHandleForReading.readDataToEndOfFile()
            let diagnostic = errors.fileHandleForReading.readDataToEndOfFile()
            process.waitUntilExit()
            guard process.terminationStatus == 0 else { throw Argon6Error(String(data: diagnostic, encoding: .utf8) ?? "Ошибка регистрации") }
            return data
        }.value
    }
    private func enroll() {
        guard let input = selectFile() else { return }
        busy = true
        Task { @MainActor in
            defer { busy = false }
            do {
                guard let broker = model.argon6Broker else { throw Argon6Error("Брокер недоступен") }
                try broker.keys.ensureKey(profileID.uuidString)
                let request = try await helper(action: "request", input: input)
                let panel = NSSavePanel(); panel.allowedContentTypes = [.json]; panel.nameFieldStringValue = "argon6-request.json"
                if panel.runModal() == .OK, let url = panel.url {
                    try request.write(to: url, options: [.atomic])
                    try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
                    message = "Передайте публичный запрос оператору CA; затем импортируйте ответ"
                }
            } catch { message = error.localizedDescription }
        }
    }
    private func install() {
        guard let input = selectFile() else { return }
        busy = true
        Task { @MainActor in
            defer { busy = false }
            do { _ = try await helper(action: "import", input: input); message = "Сертификат проверен и установлен" }
            catch { message = error.localizedDescription }
        }
    }
}
