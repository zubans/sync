import AVFoundation
import CoreMedia
import Foundation
import ScreenCaptureKit

public enum ScreenCaptureSystemError: Error, LocalizedError {
    case noDisplay
    case failed(String)

    public var errorDescription: String? {
        switch self {
        case .noDisplay: return "Не найден ни один дисплей для захвата системного звука."
        case .failed(let message): return "Захват системного звука (ScreenCaptureKit) не удался: \(message)"
        }
    }
}

/// Системный звук через ScreenCaptureKit — запасной источник на случай, если Core Audio Tap
/// на этой macOS не отдаёт звук (нужно разрешение «Запись экрана», которое пользователь
/// выдаёт приложению один раз в настройках macOS). Захватывается звук всего дисплея,
/// кроме звука нашего процесса; видео при этом минимальное (2×2) — нужен только звук.
public final class ScreenCaptureSystemRecorder: NSObject, SCStreamDelegate, SCStreamOutput {
    private let fileURL: URL
    private let queue = DispatchQueue(label: "sync-recorder.screen-capture")
    private var stream: SCStream?
    private var file: AVAudioFile?
    private var converter: AudioConverterToCommon?
    public private(set) var startedHostNs: UInt64?
    /// Диагностика в духе tap-рекордера: буферов пришло / записано.
    public private(set) var receivedBuffers = 0
    public private(set) var writtenBuffers = 0

    public init(fileURL: URL) {
        self.fileURL = fileURL
    }

    public func start() throws {
        let content = try awaitSync {
            try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: false)
        }
        guard let display = content.displays.first else { throw ScreenCaptureSystemError.noDisplay }

        let filter = SCContentFilter(display: display, excludingWindows: [])
        let configuration = SCStreamConfiguration()
        configuration.capturesAudio = true
        configuration.excludesCurrentProcessAudio = true
        configuration.sampleRate = Int(RecorderFormat.sampleRate)
        configuration.channelCount = 1
        configuration.width = 2
        configuration.height = 2
        configuration.minimumFrameInterval = CMTime(value: 1, timescale: 1)
        configuration.queueDepth = 5

        file = try AVAudioFile(forWriting: fileURL, settings: RecorderAudioFormat.settings(),
                               commonFormat: .pcmFormatFloat32, interleaved: false)
        startedHostNs = nil

        let newStream = SCStream(filter: filter, configuration: configuration, delegate: self)
        try newStream.addStreamOutput(self, type: .audio, sampleHandlerQueue: queue)
        try awaitSync {
            try await newStream.startCapture()
        }
        stream = newStream
    }

    public func stop() {
        if let stream {
            _ = try? awaitSync {
                try await stream.stopCapture()
            }
        }
        stream = nil
        queue.sync {}
        file = nil
        converter = nil
    }

    // MARK: - SCStreamOutput

    public func stream(_ stream: SCStream, didOutputSampleBuffer sampleBuffer: CMSampleBuffer,
                       of type: SCStreamOutputType) {
        guard type == .audio, CMSampleBufferIsValid(sampleBuffer),
              CMSampleBufferGetNumSamples(sampleBuffer) > 0,
              let buffer = pcmBuffer(from: sampleBuffer) else { return }
        receivedBuffers += 1
        if startedHostNs == nil {
            startedHostNs = HostTime.nowNs()
        }
        if converter == nil {
            converter = AudioConverterToCommon(inputFormat: buffer.format)
        }
        for chunk in converter?.convert(buffer) ?? [buffer] {
            do {
                try file?.write(from: chunk)
                writtenBuffers += 1
            } catch {
                // Писатель умер — запись продолжится пустыми кусками, финализатор честно скажет «нет звука».
            }
        }
    }

    public func stream(_ stream: SCStream, didStopWithError error: Error) {
        // Остановка по ошибке видна постфактум по пустому потоку; здесь только останавливаемся.
        stream.stopCapture(completionHandler: nil)
        self.stream = nil
    }

    private func pcmBuffer(from sampleBuffer: CMSampleBuffer) -> AVAudioPCMBuffer? {
        guard let formatDescription = CMSampleBufferGetFormatDescription(sampleBuffer),
              let asbd = CMAudioFormatDescriptionGetStreamBasicDescription(formatDescription),
              let format = AVAudioFormat(streamDescription: asbd) else { return nil }
        let frames = AVAudioFrameCount(CMSampleBufferGetNumSamples(sampleBuffer))
        guard let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: frames),
              let block = CMSampleBufferGetDataBuffer(sampleBuffer) else { return nil }
        buffer.frameLength = frames
        let length = CMBlockBufferGetDataLength(block)
        let destination = buffer.mutableAudioBufferList.pointee.mBuffers.mData
        guard destination != nil else { return nil }
        let copied = CMBlockBufferCopyDataBytes(block, atOffset: 0, dataLength: length, destination: destination!)
        return copied == noErr ? buffer : nil
    }

    // MARK: - Синхронизация async API ScreenCaptureKit

    private func awaitSync<T>(_ body: @Sendable @escaping () async throws -> T) throws -> T {
        let semaphore = DispatchSemaphore(value: 0)
        var result: Result<T, Error>?
        Task {
            do {
                result = .success(try await body())
            } catch {
                result = .failure(error)
            }
            semaphore.signal()
        }
        semaphore.wait()
        switch result! {
        case .success(let value): return value
        case .failure(let error): throw ScreenCaptureSystemError.failed(error.localizedDescription)
        }
    }

}
