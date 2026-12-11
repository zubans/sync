import AVFoundation
import Foundation

public enum AudioFinalizerError: Error, LocalizedError {
    case noAudio
    case exportFailed(String)

    public var errorDescription: String? {
        switch self {
        case .noAudio: return "В записи нет звука — ни микрофона, ни системного звука не получилось."
        case .exportFailed(let message): return "Не удалось собрать файл записи: \(message)"
        }
    }
}

/// Сводит CAF-потоки (микрофон и системный звук пишутся отдельными файлами — так переживают
/// сбой процесса) в m4a/AAC частями по лимиту KB. Сведение офлайн: сдвиг между источниками —
/// по хост-времени первого буфера каждого, громкости складываются с отсечением (как на Android).
public enum AudioFinalizer {
    public static let sampleRate = RecorderFormat.sampleRate

    /// - Returns: файлы частей `part-N.m4a` в `directory` и длительность записи в мс.
    public static func finalize(directory: URL, micURL: URL?, systemURL: URL?,
                                micStartNs: UInt64?, systemStartNs: UInt64?,
                                segmentSeconds: Int) throws -> (parts: [URL], durationMs: Int) {
        let mic = openSource(micURL)
        let system = openSource(systemURL)
        guard mic != nil || system != nil else { throw AudioFinalizerError.noAudio }

        let micDelay = delay(of: micStartNs, other: systemStartNs)
        let systemDelay = delay(of: systemStartNs, other: micStartNs)

        let mixedURL = directory.appendingPathComponent("mixed.caf")
        let durationMs = try mix(mic: mic, system: system,
                                 micDelay: micDelay, systemDelay: systemDelay,
                                 to: mixedURL)

        let parts = try exportParts(mixedURL: mixedURL, directory: directory,
                                    segmentSeconds: segmentSeconds)
        try? FileManager.default.removeItem(at: mixedURL)
        return (parts, durationMs)
    }

    private static func delay(of startNs: UInt64?, other: UInt64?) -> Int {
        guard let startNs, let other else { return 0 }
        return AudioMix.delaySamples(earlyStartNs: min(startNs, other), lateStartNs: startNs, sampleRate: sampleRate)
    }

    private static func openSource(_ url: URL?) -> AVAudioFile? {
        guard let url, FileManager.default.fileExists(atPath: url.path),
              let file = try? AVAudioFile(forReading: url), file.length > 0 else { return nil }
        return file
    }

    private static func mix(mic: AVAudioFile?, system: AVAudioFile?,
                            micDelay: Int, systemDelay: Int, to url: URL) throws -> Int {
        let format = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: sampleRate,
                                   channels: 1, interleaved: false)!
        let settings: [String: Any] = [
            AVFormatIDKey: kAudioFormatLinearPCM,
            AVSampleRateKey: sampleRate,
            AVNumberOfChannelsKey: 1,
            AVLinearPCMBitDepthKey: 32,
            AVLinearPCMIsFloatKey: true,
            AVLinearPCMIsNonInterleaved: false,
        ]
        let output = try AVAudioFile(forWriting: url, settings: settings, commonFormat: .pcmFormatFloat32, interleaved: false)

        let total = max(frames(of: mic) + AVAudioFrameCount(micDelay),
                        frames(of: system) + AVAudioFrameCount(systemDelay))
        guard total > 0 else { throw AudioFinalizerError.noAudio }

        let chunkFrames = AVAudioFrameCount(sampleRate) // по секунде
        var position: AVAudioFrameCount = 0
        while position < total {
            let count = min(chunkFrames, total - position)
            let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: count)!
            buffer.frameLength = count
            let channels = buffer.floatChannelData![0]
            memset(channels, 0, MemoryLayout<Float>.stride * Int(count))

            if let mic {
                mixSlice(mic, at: position, delay: micDelay, count: count, into: channels, format: format)
            }
            if let system {
                mixSlice(system, at: position, delay: systemDelay, count: count, into: channels, format: format)
            }
            try output.write(from: buffer)
            position += count
        }
        return Int(Double(total) / sampleRate * 1000)
    }

    private static func frames(of file: AVAudioFile?) -> AVAudioFrameCount {
        AVAudioFrameCount(clamping: file?.length ?? 0)
    }

    /// Подмешивает кусок источника, попадающий в выходной интервал `[position, position+count)`:
    /// источник начался позже на `delay` отсчётов — до его старта в выходе тишина,
    /// дальше его отсчёты сдвинуты на `delay`. Источники пишутся в общей частоте (48 кГц моно),
    /// поэтому конвертер на сведении не нужен.
    private static func mixSlice(_ file: AVAudioFile, at position: AVAudioFrameCount, delay: Int,
                                 count: AVAudioFrameCount, into base: UnsafeMutablePointer<Float>,
                                 format: AVAudioFormat) {
        let delayFrames = AVAudioFrameCount(delay)
        guard position + count > delayFrames else { return }
        let outputOffset = position < delayFrames ? delayFrames - position : 0
        let framesToRead = count - outputOffset
        file.framePosition = AVAudioFramePosition(position > delayFrames ? position - delayFrames : 0)
        let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: framesToRead)!
        do {
            try file.read(into: buffer)
        } catch {
            return
        }
        guard buffer.frameLength > 0, let channels = buffer.floatChannelData?[0] else { return }
        AudioMix.mix(base: base.advanced(by: Int(outputOffset)), count: Int(framesToRead),
                     extra: channels, extraCount: Int(buffer.frameLength))
    }

    private static func exportParts(mixedURL: URL, directory: URL, segmentSeconds: Int) throws -> [URL] {
        let asset = AVURLAsset(url: mixedURL)
        let durationSeconds = CMTimeGetSeconds(asset.duration)
        guard durationSeconds > 0 else { throw AudioFinalizerError.noAudio }

        var parts: [URL] = []
        var start = 0.0
        var index = 1
        while start < durationSeconds {
            let length = min(Double(segmentSeconds), durationSeconds - start)
            let url = directory.appendingPathComponent("part-\(index).m4a")
            try export(asset: asset, to: url,
                       range: CMTimeRange(start: CMTime(seconds: start, preferredTimescale: 600),
                                          duration: CMTime(seconds: length, preferredTimescale: 600)))
            parts.append(url)
            start += length
            index += 1
        }
        return parts
    }

    private static func export(asset: AVAsset, to url: URL, range: CMTimeRange) throws {
        try? FileManager.default.removeItem(at: url)
        guard let session = AVAssetExportSession(asset: asset, presetName: AVAssetExportPresetAppleM4A) else {
            throw AudioFinalizerError.exportFailed("экспортёр m4a недоступен")
        }
        session.outputURL = url
        session.outputFileType = .m4a
        session.timeRange = range
        let semaphore = DispatchSemaphore(value: 0)
        var failure: Error?
        session.exportAsynchronously {
            if session.status == .failed || session.status == .cancelled {
                failure = session.error ?? AudioFinalizerError.exportFailed("статус \(session.status.rawValue)")
            }
            semaphore.signal()
        }
        semaphore.wait()
        if let failure { throw failure }
    }
}


/// Пиковый уровень CAF-источника: нужен, чтобы после записи честно сказать «голосов собеседников
/// в файле нет», если системный захват подключился, но отдал тишину.
public enum AudioLevels {
    public static func peak(of url: URL) -> Float {
        guard let file = try? AVAudioFile(forReading: url), file.length > 0,
              let format = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: RecorderFormat.sampleRate,
                                         channels: 1, interleaved: false) else { return 0 }
        var peak: Float = 0
        var position: AVAudioFramePosition = 0
        let chunk = AVAudioFrameCount(RecorderFormat.sampleRate)
        while position < file.length {
            let count = AVAudioFrameCount(UInt32(Swift.min(Int64(chunk), file.length - position)))
            file.framePosition = position
            guard let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: count) else { break }
            do {
                try file.read(into: buffer)
            } catch {
                break
            }
            guard buffer.frameLength > 0, let channels = buffer.floatChannelData?[0] else { break }
            for i in 0..<Int(buffer.frameLength) {
                peak = max(peak, abs(channels[i]))
            }
            position += AVAudioFramePosition(buffer.frameLength)
        }
        return peak
    }
}
