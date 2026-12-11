import AVFoundation
import Foundation

public enum MicRecorderError: Error, LocalizedError {
    case unavailable
    case fileFailed(String)

    public var errorDescription: String? {
        switch self {
        case .unavailable: return "Микрофон недоступен (нет разрешения или занят другим приложением)."
        case .fileFailed(let message): return "Не удалось записать микрофон: \(message)"
        }
    }
}

/// Микрофон через AVAudioEngine → моно CAF 48 кГц. Отдельный файл источника —
/// переживает сбой процесса наравне с системным звуком.
public final class MicRecorder {
    private let engine = AVAudioEngine()
    private let fileURL: URL
    private let queue = DispatchQueue(label: "sync-recorder.mic")
    private var file: AVAudioFile?
    private var converter: AudioConverterToCommon?
    public private(set) var startedHostNs: UInt64?

    public init(fileURL: URL) {
        self.fileURL = fileURL
    }

    public func start() throws {
        let input = engine.inputNode
        let format = input.outputFormat(forBus: 0)
        guard format.channelCount > 0, format.sampleRate > 0 else { throw MicRecorderError.unavailable }
        do {
            file = try AVAudioFile(forWriting: fileURL, settings: RecorderAudioFormat.settings(),
                                   commonFormat: .pcmFormatFloat32, interleaved: false)
        } catch {
            throw MicRecorderError.fileFailed(error.localizedDescription)
        }
        converter = AudioConverterToCommon(inputFormat: format)
        startedHostNs = nil
        let queue = self.queue
        input.installTap(onBus: 0, bufferSize: 4096, format: format) { [weak self] buffer, when in
            guard let self else { return }
            if startedHostNs == nil {
                startedHostNs = HostTime.nanos(machTime: UInt64(when.hostTime))
            }
            let converted = converter?.convert(buffer) ?? [buffer]
            queue.async { [weak self] in
                guard let self, let file else { return }
                for chunk in converted {
                    try? file.write(from: chunk)
                }
            }
        }
        engine.prepare()
        do {
            try engine.start()
        } catch {
            input.removeTap(onBus: 0)
            throw MicRecorderError.fileFailed(error.localizedDescription)
        }
    }

    public func stop() {
        engine.inputNode.removeTap(onBus: 0)
        engine.stop()
        queue.sync {}
        file = nil
        converter = nil
    }
}
