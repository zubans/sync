import AVFoundation
import Foundation

/// Общая частота записи: оба источника приводятся к ней конвертерами AVFoundation.
public enum RecorderAudioFormat {
    public static var common: AVAudioFormat {
        AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: RecorderFormat.sampleRate,
                      channels: 1, interleaved: false)!
    }

    public static func settings() -> [String: Any] {
        [
            AVFormatIDKey: kAudioFormatLinearPCM,
            AVSampleRateKey: RecorderFormat.sampleRate,
            AVNumberOfChannelsKey: 1,
            AVLinearPCMBitDepthKey: 32,
            AVLinearPCMIsFloatKey: true,
            AVLinearPCMIsNonInterleaved: false,
        ]
    }
}

/// Хост-время CoreAudio (`mHostTime` / `AVAudioTime.hostTime`) — в наносекунды, для сдвига при сведении.
public enum HostTime {
    public static func nanos(machTime: UInt64) -> UInt64 {
        var timebase = mach_timebase_info_data_t()
        mach_timebase_info(&timebase)
        return machTime * UInt64(timebase.numer) / UInt64(timebase.denom)
    }

    public static func nowNs() -> UInt64 {
        nanos(machTime: mach_absolute_time())
    }
}

/// Конвертер одного источника к общей частоте; создавать на поток источника.
///
/// Потоковый `AVAudioConverter` копит вход (прайминг SRC) и на очередном буфере может вернуть
/// NoDataNow, не отдав ничего: поэтому вход копим в очередь, гоняем конвертер, пока он отдаёт
/// данные, и возвращаем все готовые куски. Конец потока не сигналим никогда — иначе конвертер
/// без сброса не примет следующие буферы живого потока.
final class AudioConverterToCommon {
    private let inputFormat: AVAudioFormat
    private var converter: AVAudioConverter?
    private let outputFormat = RecorderAudioFormat.common
    private var pendingInput: [AVAudioPCMBuffer] = []

    init(inputFormat: AVAudioFormat) {
        self.inputFormat = inputFormat
        // Формат уже общий (48 кГц моно Float32 на типовом железе) — конвертер не нужен вовсе:
        // он только добавляет задержку прайминга и NoDataNow на каждом буфере.
        if !inputFormat.isEqual(to: outputFormat) {
            converter = AVAudioConverter(from: inputFormat, to: outputFormat)
        }
    }

    /// Буферы общей частоты, готовые к записи (может быть пусто вначале — конвертер праймится).
    func convert(_ buffer: AVAudioPCMBuffer) -> [AVAudioPCMBuffer] {
        guard let converter else { return [buffer] }
        pendingInput.append(buffer)
        var produced: [AVAudioPCMBuffer] = []
        while let out = AVAudioPCMBuffer(pcmFormat: outputFormat, frameCapacity: 8192) {
            var error: NSError?
            let status = converter.convert(to: out, error: &error) { _, inStatus in
                if self.pendingInput.isEmpty {
                    inStatus.pointee = .noDataNow
                    return nil
                }
                inStatus.pointee = .haveData
                return self.pendingInput.removeFirst()
            }
            if out.frameLength > 0 {
                produced.append(out)
            }
            if status != .haveData {
                break
            }
        }
        return produced
    }
}
