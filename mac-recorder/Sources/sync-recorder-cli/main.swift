import Foundation
import SyncRecorderCore

// Диагностика и ручная проверка захвата без UI:
//   sync-recorder-cli processes                      — снимки CoreAudio-процессов (JSON)
//   sync-recorder-cli candidates                     — кого детектор считает созвоном
//   sync-recorder-cli tap-test [--bundle ID]         — создать/убрать tap системного звука
//   sync-recorder-cli record --seconds N --out DIR [--mic-only|--no-system]
//                                                    — записать микрофон (+ системный звук) и свести в m4a
// Разрешение на микрофон в CLI спросит Терминал; для регулярной работы — приложение SyncRecorder.app.

let args = CommandLine.arguments
let command = args.dropFirst().first ?? "help"

func option(_ name: String) -> String? {
    guard let index = args.firstIndex(of: name), index + 1 < args.count else { return nil }
    return args[index + 1]
}

func printSnapshots() {
    let snapshots = AudioProcesses.snapshots()
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    if let data = try? encoder.encode(snapshots), let text = String(data: data, encoding: .utf8) {
        print(text)
    }
}

func makeMode(bundle: String?) -> SystemTapMode {
    if let bundle {
        return .bundleIDs([bundle])
    }
    return .globalExcludingSelf
}

switch command {
case "processes":
    printSnapshots()
case "candidates":
    let includeUnknown = args.contains("--unknown")
    let candidates = CallDetection.candidates(
        snapshots: AudioProcesses.snapshots(),
        ownPID: ProcessInfo.processInfo.processIdentifier,
        includeUnknownWithMic: includeUnknown
    )
    for candidate in candidates {
        print("\(candidate.bundleID ?? "?")\t\(candidate.displayName)\tPID \(candidate.pids)")
    }
    if candidates.isEmpty { print("Созвонов не видно.") }
case "tap-test":
    let mode = option("--pid").flatMap(Int32.init).map { SystemTapMode.processes(AudioProcesses.objectIDs(forPIDs: [$0])) } ?? makeMode(bundle: option("--bundle"))
    switch SystemTapRecorder.verifyAvailable(mode: mode) {
    case .success:
        print("Tap системного звука: доступен.")
    case .failure(let error):
        print("Tap недоступен: \(error.localizedDescription)")
        exit(2)
    }
case "tap-record":
    let seconds = option("--seconds").flatMap(Int.init) ?? 4
    let out = URL(fileURLWithPath: option("--out") ?? "/tmp/sync-recorder-tap.caf")
    let mode = option("--pid").flatMap(Int32.init).map { SystemTapMode.processes(AudioProcesses.objectIDs(forPIDs: [$0])) } ?? makeMode(bundle: option("--bundle"))
    let recorder = SystemTapRecorder(fileURL: out)
    do {
        try recorder.start(mode: mode)
        print("Tap идёт \(seconds) с в \(out.path)…")
        for _ in 0..<seconds {
            Thread.sleep(forTimeInterval: 1)
            print("  буферов пришло: \(recorder.receivedBuffers), записано: \(recorder.writtenBuffers)")
        }
        recorder.stop()
        print("Итог: пришло \(recorder.receivedBuffers), записано \(recorder.writtenBuffers), файл \(out.path)")
    } catch {
        fputs("Ошибка tap: \(error.localizedDescription)\n", stderr)
        exit(1)
    }
case "record":
    let seconds = option("--seconds").flatMap(Int.init) ?? 5
    let out = URL(fileURLWithPath: option("--out") ?? "/tmp/sync-recorder-test", isDirectory: true)
    try? FileManager.default.createDirectory(at: out, withIntermediateDirectories: true)

    let store = RecordingStore(folder: out)
    let engine = RecorderEngine(store: store)
    var configuration = RecorderEngine.Configuration()
    configuration.includeSystemAudio = !args.contains("--mic-only") && !args.contains("--no-system")
    configuration.globalSystemAudioWhenNoCandidate = true
    do {
        let recording = try engine.start(configuration: configuration)
        print("Идёт запись \(recording.id) (\(seconds) с)…")
        Thread.sleep(forTimeInterval: TimeInterval(seconds))
        let finished = try engine.stop(audioMaxMinutes: 60)
        print("Готово: \(store.parts(id: finished.id).map(\.path)) длительность \(finished.durationMs) мс, системный звук: \(finished.systemAudioAvailable)")
    } catch {
        fputs("Ошибка записи: \(error.localizedDescription)\n", stderr)
        exit(1)
    }
default:
    print("""
    sync-recorder-cli — проверка захвата SyncRecorder
      processes                      снимки CoreAudio-процессов (JSON)
      candidates [--unknown]         кого детектор считает созвоном
      tap-test [--bundle ID]         проверить tap системного звука
      record --seconds N --out DIR   записать микрофон+системный звук в DIR и свести в m4a
    """)
}
